"""Attach room-appearance support and a location-held-out display evaluation to a trained pose model."""

import argparse
import errno
import hashlib
import io
import json
import math
from pathlib import Path
import tempfile
import zipfile

import numpy as np
import onnx
from onnx import TensorProto, helper, numpy_helper
import onnxruntime as ort
from PIL import Image

from reference_views import rolled_view, spatial_splits
from service import Unverified, decode_pose, image_support


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def unit_rows(matrix):
    return matrix / np.maximum(np.linalg.norm(matrix, axis=1, keepdims=True), 1e-10)


def session(model):
    options = ort.SessionOptions()
    options.intra_op_num_threads = 2
    options.inter_op_num_threads = 1
    return ort.InferenceSession(
        model.SerializeToString(), options, providers=["CPUExecutionProvider"]
    )


def pixels(image, size):
    return np.ascontiguousarray(
        np.asarray(
            image.convert("RGB").resize(size, Image.Resampling.LANCZOS), np.float32
        ).transpose(2, 0, 1)[None]
    )


def supports(image):
    try:
        image_support(image)
        return True
    except Unverified:
        return False


def freeze_support(model, output, mean, references):
    graph = model.graph
    graph.initializer.extend(
        [
            numpy_helper.from_array(mean.astype(np.float32), "display_reference_mean"),
            numpy_helper.from_array(
                unit_rows(references - mean).T.astype(np.float32), "display_reference_vectors"
            ),
        ]
    )
    graph.node.extend(
        [
            helper.make_node("Sub", [output, "display_reference_mean"], ["display_centered"]),
            helper.make_node(
                "LpNormalization", ["display_centered"], ["display_unit"], axis=1, p=2
            ),
            helper.make_node(
                "MatMul", ["display_unit", "display_reference_vectors"], ["display_cosines"]
            ),
            helper.make_node(
                "ReduceMax", ["display_cosines"], ["room_similarity"], axes=[1], keepdims=0
            ),
        ]
    )
    graph.output.append(helper.make_tensor_value_info("room_similarity", TensorProto.FLOAT, [1]))
    onnx.checker.check_model(model)


def spread_and_error(heads, truth):
    pose = decode_pose(heads, 0.0)
    # decode_pose uses the displayed Z-up basis; map rotations/position below
    # use the native Y-up basis of the labeled, rendered reference pictures.
    convert = np.array([[1.0, 0, 0], [0, 0, -1.0], [0, 1.0, 0]])
    estimated = np.column_stack([pose[key] for key in ("right", "down", "forward")])
    actual = convert @ truth[:3, :3]
    angle = math.degrees(math.acos(np.clip((np.sum(estimated * actual) - 1) / 2, -1.0, 1.0)))
    translation = np.linalg.norm(np.asarray(pose["position_m"]) - convert @ truth[:3, 3])
    return pose["head_spread_m"], pose["head_spread_deg"], float(translation), angle


def evaluate(rows, scores, limits):
    measured = []
    for row, score in zip(rows, scores):
        if (
            row["supported"]
            and score >= limits["min_room_similarity"]
            and row["m"] <= limits["max_head_spread_m"]
            and row["deg"] <= limits["max_head_spread_deg"]
        ):
            measured.append(row)
    result = dict(
        examples=len(rows),
        reference_views=len({r["index"] for r in rows}),
        accepted_examples=len(measured),
        accepted_views=len({r["index"] for r in measured}),
        location_tiles=len({r["tile"] for r in rows}),
        accepted_tiles=len({r["tile"] for r in measured}),
    )
    if measured:
        for unit, name in (("t", "m"), ("a", "deg")):
            errs = [r[unit] for r in measured]
            result["median_" + name], result["p90_" + name] = map(
                float, np.quantile(errs, [0.5, 0.9])
            )
    return result


def publish_pair(staging, out):
    """Publish the graph and its digest-bound metadata in one filesystem operation."""
    try:
        staging.rename(out)
    except OSError as exc:
        if exc.errno not in (errno.ENOTEMPTY, errno.EEXIST):
            raise
        names = {"pose.onnx", "pose-model.json"}
        if not out.is_dir() or not all(
            (out / item).is_file() and digest(out / item) == digest(staging / item)
            for item in names
        ):
            raise FileExistsError(f"Different model artifacts already exist at {out}") from exc


def export(bank, model_dir, camera_file, physical_references, out):
    if out.resolve() == model_dir.resolve():
        raise ValueError("Export calibration to a separate directory from the trained model")
    parent = json.loads((model_dir / "pose-model.json").read_bytes())
    original = model_dir / "pose.onnx"
    if parent["model_sha256"] != digest(original):
        raise ValueError("Pose metadata and network do not match")
    camera = json.loads(camera_file.read_bytes())
    if not camera.get("id") or not camera.get("source") or len(camera.get("room_sha256", "")) != 64:
        raise ValueError("A camera identity and room digest are required")
    model = onnx.load(original)
    if {v.name for v in model.graph.output} != {"heads"}:
        raise ValueError("Expected the original RGB pose export with its heads output")
    # Use the exact trained graph, including its normalization, in both offline
    # evaluation and deployment. The pose heads themselves retain all weights.
    encoder = next(
        node.input[0]
        for node in model.graph.node
        if node.op_type == "Sub" and "regressor.mean" in node.input
    )
    dim = next(v.dims[0] for v in model.graph.initializer if v.name == "regressor.mean")
    model.graph.output.append(helper.make_tensor_value_info(encoder, TensorProto.FLOAT, [1, dim]))
    probe = session(model)
    size = tuple(parent["image_size"])
    rows, embeddings = [], []
    with zipfile.ZipFile(bank) as archive:
        labels = json.loads(archive.read("labels.json"))
        for key in ("frame", "archive_sha256", "bank_sha256"):
            if labels[key] != parent[key]:
                raise ValueError("Reference bank and trained room differ: " + key)
        views = labels["views"]
        tiles = [
            tuple(np.floor(np.asarray(v["world_from_camera"])[[0, 2], 3] / 0.75).astype(int))
            for v in views
        ]
        groups = spatial_splits(tiles, parent["seed"])
        if groups.count("train") != parent["train_reference_views"]:
            raise ValueError("Reference split differs from the original fitted model")
        for index, view in enumerate(views):
            image = (
                Image.open(io.BytesIO(archive.read(view["image"])))
                .convert("RGB")
                .resize(size, Image.Resampling.LANCZOS)
            )
            truth = np.asarray(view["world_from_camera"], float)
            for roll in (0, -15, 15):
                picture, transform = (
                    rolled_view(image, truth, roll, 1.0) if roll else (image, truth)
                )
                heads, embedding = probe.run(["heads", encoder], {"rgb": pixels(picture, size)})
                m, deg, t, a = spread_and_error(heads[0], transform)
                rows.append(
                    dict(
                        group=groups[index],
                        tile=tiles[index],
                        index=index,
                        supported=supports(picture),
                        m=m,
                        deg=deg,
                        t=t,
                        a=a,
                    )
                )
                embeddings.append(embedding[0])
    embeddings = np.asarray(embeddings)
    train = np.array([r["group"] == "train" and r["supported"] for r in rows])
    if not train.any():
        raise ValueError("The training reference bank contains no textured room views")
    refs = embeddings[train]
    mean = refs.mean(axis=0)
    physical = []
    hashes = []
    for path in physical_references:
        if digest(path) in hashes:
            raise ValueError("Duplicate physical reference")
        with Image.open(path) as image:
            if not supports(image):
                raise ValueError("Physical reference has insufficient image detail")
            physical.append(probe.run([encoder], {"rgb": pixels(image, size)})[0][0])
        hashes.append(digest(path))
    if physical:
        refs = np.concatenate((refs, np.asarray(physical)), axis=0)
    # Room-centered features suppress components common to unrelated images.
    # A physical reference contributes appearance alone, never a camera pose.
    cosines = np.einsum(
        "ij,kj->ik", unit_rows(embeddings - mean), unit_rows(refs - mean), optimize=False
    )
    score = np.clip(cosines.max(axis=1), -1.0, 1.0)
    calibration = {}
    for r, s in zip(rows, score):
        if r["group"] == "calibration" and r["supported"]:
            calibration.setdefault(r["index"], []).append((s, r["m"], r["deg"]))
    if len(calibration) < 10:
        raise ValueError("Insufficient independent calibration viewpoints")
    # Set operating limits before evaluating the disjoint test tiles. Three
    # rolls count as one viewpoint, including its weakest appearance and
    # largest ensemble spreads. These are selection thresholds, not a
    # probability that a physical estimate lies inside a specified radius.
    by_view = np.array(
        [
            [min(v[0] for v in vs), max(v[1] for v in vs), max(v[2] for v in vs)]
            for vs in calibration.values()
        ]
    )
    limits = dict(
        min_room_similarity=float(np.quantile(by_view[:, 0], 0.10)),
        max_head_spread_m=float(np.quantile(by_view[:, 1], 0.975)),
        max_head_spread_deg=float(np.quantile(by_view[:, 2], 0.975)),
    )
    validation = {}
    for group in ("calibration", "test"):
        indices = [i for i, r in enumerate(rows) if r["group"] == group]
        validation[group] = evaluate([rows[i] for i in indices], score[indices], limits)
    held = validation["test"]
    if held["accepted_views"] < 10 or held["accepted_tiles"] < 2:
        raise ValueError("Too few independent held-out room viewpoints support this display model")
    del model.graph.output[-1]
    freeze_support(model, encoder, mean, refs)
    size_check = np.zeros((1, 3, size[1], size[0]), np.float32)
    expected, embedding = probe.run(["heads", encoder], {"rgb": size_check})
    heads, observed = session(model).run(["heads", "room_similarity"], {"rgb": size_check})
    np.testing.assert_allclose(heads, expected, rtol=1e-5, atol=1e-5)
    expected_cosines = np.einsum(
        "ij,kj->ik", unit_rows(embedding - mean), unit_rows(refs - mean), optimize=False
    )
    np.testing.assert_allclose(observed, np.max(expected_cosines, axis=1), atol=1e-5)
    out.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=out.parent) as name:
        staging = Path(name) / "model"
        staging.mkdir()
        onnx.save(model, staging / "pose.onnx")
        model_hash = digest(staging / "pose.onnx")
        record = dict(
            schema="wendy.camera-ml-display.v1",
            model_sha256=model_hash,
            archive_sha256=parent["archive_sha256"],
            bank_sha256=parent["bank_sha256"],
            frame=parent["frame"],
            room_sha256=camera["room_sha256"],
            camera=camera["id"],
            source=camera["source"],
            input_model_sha256=parent["model_sha256"],
            reference_bank_zip_sha256=digest(bank),
            physical_reference_sha256=hashes,
            validation_samples=held["accepted_views"],
            validation_tiles=held["accepted_tiles"],
            rendered_validation=validation,
            physical_accuracy_measured=False,
            **limits,
        )
        parent.update(model_sha256=model_hash, display_calibration=record)
        (staging / "pose-model.json").write_text(
            json.dumps(parent, indent=2, allow_nan=False) + "\n"
        )
        publish_pair(staging, out)
    return record


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--model", required=True, type=Path)
    parser.add_argument("--bank", required=True, type=Path)
    parser.add_argument("--camera", required=True, type=Path)
    parser.add_argument(
        "--reference",
        type=Path,
        action="append",
        default=[],
        help="Previously verified physical image from this room and camera; appearance reference only",
    )
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    print(
        json.dumps(export(args.bank, args.model, args.camera, args.reference, args.out), indent=2)
    )
