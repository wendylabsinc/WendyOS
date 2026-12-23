"""Train an RGB-only position and rotation regressor from a House reference bank."""
import argparse
import hashlib
import io
import json
from pathlib import Path
import zipfile

import numpy as np
from PIL import Image, ImageEnhance
import torch
from torch import nn
from torch.nn import functional as F
from torchvision.models import resnet18, ResNet18_Weights

from reference_views import rolled_view, spatial_splits

SIZE = (160, 120)
SEED = 1427


class Encoder(nn.Sequential):
    def __init__(self):
        trunk = resnet18(weights=ResNet18_Weights.IMAGENET1K_V1)
        super().__init__(*list(trunk.children())[:7], nn.AvgPool2d((4, 5)), nn.Flatten())
        self.register_buffer("mean", torch.tensor([.485, .456, .406]).reshape(1, 3, 1, 1))
        self.register_buffer("std", torch.tensor([.229, .224, .225]).reshape(1, 3, 1, 1))

    def forward(self, image):
        x = (image / 255. - self.mean) / self.std
        # Registered buffers are not layers.
        return super().forward(x)


def read_features(path, encoder, device):
    rng = np.random.default_rng(SEED)
    pixels, targets, groups = [], [], []
    batches = []
    def flush():
        batch = torch.tensor(np.stack(pixels), device=device).permute(0, 3, 1, 2).float()
        with torch.no_grad():
            batches.append(encoder(batch).cpu())
        pixels.clear()
    with zipfile.ZipFile(path) as bank:
        labels = json.loads(bank.read("labels.json"))
        for row in labels["views"]:
            pose = np.asarray(row["world_from_camera"], dtype=float)
            if (pose.shape != (4, 4) or not np.isfinite(pose).all() or
                    not np.allclose(pose[:3,:3].T @ pose[:3,:3], np.eye(3), atol=1e-4) or
                    not np.isclose(np.linalg.det(pose[:3,:3]), 1., atol=1e-4)):
                raise ValueError("Invalid reference orientation")
            tile = tuple(np.floor(pose[[0,2],3] / .75).astype(int))
            image = Image.open(io.BytesIO(bank.read(row["image"]))).convert("RGB")
            image = image.resize(SIZE, Image.Resampling.LANCZOS)
            for roll in (0., -20., -10., 10., 20., rng.uniform(-25,25), rng.uniform(-25,25)):
                zoom = 1. if roll == 0 else rng.uniform(1., 1.10)
                view, label = rolled_view(image, pose, roll, zoom)
                if roll:
                    view = ImageEnhance.Brightness(view).enhance(rng.uniform(.75, 1.25))
                    view = ImageEnhance.Color(view).enhance(rng.uniform(.65, 1.35))
                pixels.append(np.asarray(view))
                targets.append(np.r_[label[:3,3], label[:3,0], label[:3,1]])
                groups.append(tile)
                if len(pixels) == 32:
                    flush()
        if pixels:
            flush()
    labels.pop("views")
    return torch.cat(batches), torch.tensor(np.asarray(targets),dtype=torch.float32), groups, labels


def split_locations(groups):
    assignment = np.asarray(spatial_splits(groups, SEED))
    return {name: torch.tensor(np.flatnonzero(assignment == name)) for name in ("train", "calibration", "test")}


def rotations(raw):
    x = F.normalize(raw[..., :3], dim=-1)
    y = raw[..., 3:] - (x * raw[..., 3:]).sum(-1, keepdim=True) * x
    y = F.normalize(y, dim=-1)
    return torch.stack((x, y, torch.cross(x, y, dim=-1)), dim=-1)


class Regressor(nn.Module):
    def __init__(self, features, labels):
        super().__init__()
        self.register_buffer("mean", features.mean(0))
        self.register_buffer("scale", features.std(0).clamp(min=.1))
        self.register_buffer("center", labels[:,:3].mean(0))
        self.register_buffer("extent", labels[:,:3].std(0).clamp(min=.2))
        self.heads = nn.ModuleList(nn.Sequential(nn.Dropout(.12), nn.Linear(features.shape[1], 256),
                                   nn.LayerNorm(256), nn.GELU(), nn.Dropout(.15), nn.Linear(256, 9))
                                   for _ in range(3))

    def forward(self, features):
        x = (features - self.mean) / self.scale
        heads = torch.stack([head(x) for head in self.heads], dim=1)
        return torch.cat((heads[:,:,:3] * self.extent + self.center, heads[:,:,3:]), dim=-1)


def errors(pred, truth):
    rot, target = rotations(pred[:,3:]), rotations(truth[:,3:])
    cos = ((rot * target).sum((1,2)) - 1) / 2
    return (pred[:,:3] - truth[:,:3]).norm(dim=-1), cos.clamp(-1,1).acos().rad2deg()


class PoseNetwork(nn.Module):
    def __init__(self, encoder, regressor):
        super().__init__()
        self.encoder, self.regressor = encoder, regressor

    def forward(self, rgb):
        return self.regressor(self.encoder(rgb))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bank", type=Path)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    torch.manual_seed(SEED)
    torch.set_num_threads(4)
    device = "mps" if torch.backends.mps.is_available() else "cuda" if torch.cuda.is_available() else "cpu"
    encoder = Encoder().eval().to(device)
    features, truth, groups, meta = read_features(args.bank, encoder, device)
    split = split_locations(groups)
    print("Views with roll augmentation:", {k: len(v) for k,v in split.items()}, flush=True)
    train = split["train"]
    regressor = Regressor(features[train], truth[train])
    opt = torch.optim.AdamW(regressor.parameters(), lr=.0012)
    scheduler = torch.optim.lr_scheduler.CosineAnnealingLR(opt, 80)
    for epoch in range(80):
        for batch in train[torch.randperm(len(train))].split(96):
            estimates = regressor(features[batch])
            target = truth[batch,None,:].expand_as(estimates)
            position = F.smooth_l1_loss((estimates[:,:,:3]-target[:,:,:3])/regressor.extent,
                                        torch.zeros_like(estimates[:,:,:3]))
            orientation = F.mse_loss(estimates[:,:,3:], target[:,:,3:])
            loss = position + 2 * orientation
            opt.zero_grad()
            loss.backward()
            opt.step()
        scheduler.step()
    regressor.eval()
    report = {}
    # Fit the rendered-domain error scale only on calibration locations.
    with torch.no_grad():
        for key in ("calibration", "test"):
            idx = split[key]
            heads = regressor(features[idx])
            pred = heads.mean(1)
            t, a = errors(pred, truth[idx])
            report[key] = dict(examples=len(idx), reference_views=len(idx)//7,
                location_tiles=len({groups[i] for i in idx.tolist()}),
                median_m=float(t.median()), p90_m=float(torch.quantile(t,.9)),
                median_deg=float(a.median()), p90_deg=float(torch.quantile(a,.9)),
                within_30cm_10deg=int(((t<=.3)&(a<=10)).sum()))
    model_path = args.out / "pose.onnx"
    model = PoseNetwork(encoder.cpu(), regressor).eval()
    example = torch.rand(1,3,SIZE[1],SIZE[0])*255
    torch.onnx.export(model, example, model_path, dynamo=False, opset_version=17,
                      input_names=["rgb"], output_names=["heads"])
    import onnxruntime as ort
    expected = model(example).detach().numpy()
    actual = ort.InferenceSession(str(model_path),providers=["CPUExecutionProvider"]).run(None, {"rgb": example.numpy()})[0]
    np.testing.assert_allclose(actual, expected, rtol=2e-4, atol=2e-4)
    meta.update(schema="wendy.room-rgb-pose.v1", image_size=SIZE, seed=SEED,
                train_reference_views=len(train)//7, train_tiles=len({groups[i] for i in train.tolist()}),
                position_basis="site Y up", rotation_basis="camera X right, Y down, Z forward",
                validation=report, physical_accuracy_measured=False,
                model_sha256=hashlib.sha256(model_path.read_bytes()).hexdigest())
    (args.out/"pose-model.json").write_text(json.dumps(meta,indent=2)+"\n")
    print(json.dumps(report),flush=True)


if __name__ == "__main__":
    main()
