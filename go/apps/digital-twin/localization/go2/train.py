"""Fit and evaluate image-only, LiDAR-only and fused Go2 pose regressors."""
import argparse
import hashlib
import json
from pathlib import Path
import time

import numpy as np
import onnxruntime as ort
import torch

import agreement
from torch import nn
from torchvision.models import resnet18, ResNet18_Weights


class RGB(nn.Module):
    def __init__(self):
        super().__init__()
        net = resnet18(weights=ResNet18_Weights.IMAGENET1K_V1)
        self.network = nn.Sequential(*list(net.children())[:7], nn.AdaptiveAvgPool2d((1,2)), nn.Flatten())
        self.register_buffer("mean", torch.tensor([.485,.456,.406]).view(1,3,1,1))
        self.register_buffer("std", torch.tensor([.229,.224,.225]).view(1,3,1,1))

    def forward(self, rgb):
        return self.network((rgb.float()/255-self.mean)/self.std)


def scan_features(ranges):
    # The explicit validity channel keeps missing returns distinct from near walls.
    return torch.cat((torch.log1p(ranges), (ranges>0).float()),dim=1).flatten(1)


class Regressor(nn.Module):
    def __init__(self, examples, poses):
        super().__init__()
        self.register_buffer("mean",examples.mean(0))
        self.register_buffer("std",examples.std(0).clamp(min=.1))
        self.register_buffer("center",poses.mean(0))
        self.register_buffer("scale",poses.std(0).clamp(min=.2))
        self.net = nn.Sequential(nn.Linear(examples.shape[1],256), nn.LayerNorm(256), nn.GELU(),
                                 nn.Dropout(.12), nn.Linear(256,128), nn.GELU(), nn.Linear(128,4))

    def forward(self, features):
        return self.net((features-self.mean)/self.std)*self.scale+self.center


class Fusion(nn.Module):
    def __init__(self, encoder, head):
        super().__init__()
        self.encoder, self.head = encoder, head

    def forward(self, rgb, lidar):
        return self.head(torch.cat((self.encoder(rgb),scan_features(lidar)),dim=1))


class ScanEncoder(nn.Module):
    def forward(self, lidar):
        return scan_features(lidar)


def export_and_check(network, model_path, inputs, indices, expected):
    examples = tuple(values[:1] for values in inputs.values())
    torch.onnx.export(network.eval(), examples, str(model_path), dynamo=False, opset_version=17,
                      input_names=list(inputs), output_names=["xy_cos_sin_yaw"])
    options = ort.SessionOptions()
    options.intra_op_num_threads = 2
    session = ort.InferenceSession(str(model_path), options, providers=["CPUExecutionProvider"])
    poses = []
    for i in indices:
        sample = {name: values[i:i+1].numpy() for name, values in inputs.items()}
        raw = session.run(None, sample)[0][0]
        np.testing.assert_allclose(raw, expected[i], atol=2e-4, rtol=2e-4)
        poses.append(agreement.decode(raw))
    return np.stack(poses)


def split(pose, start):
    tiles = list(map(tuple,np.floor(pose[:,:2]/.65).astype(int)))
    test_tiles = set(tiles[start:])
    remaining = sorted(set(tiles[:start])-test_tiles)
    np.random.default_rng(1408).shuffle(remaining)
    test_tiles.update(remaining[:max(1,len(remaining)//7)])
    test = np.array([tile in test_tiles for tile in tiles[:start]])
    return np.flatnonzero(~test), np.flatnonzero(test), len(test_tiles)


def measure(predicted, truth):
    xy = np.linalg.norm(predicted[:,:2]-truth[:,:2],axis=1)
    yaw = np.arctan2(predicted[:,3],predicted[:,2])-truth[:,2]
    deg = np.abs(np.degrees(np.arctan2(np.sin(yaw),np.cos(yaw))))
    return dict(count=len(truth),median_m=float(np.median(xy)),p90_m=float(np.quantile(xy,.9)),
                median_deg=float(np.median(deg)),p90_deg=float(np.quantile(deg,.9)),
                within_30cm_10deg=float(np.mean((xy<=.3)&(deg<=10))))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("observations",type=Path)
    parser.add_argument("out",type=Path)
    args = parser.parse_args()
    args.out.mkdir(parents=True,exist_ok=True)
    begun = time.monotonic()
    torch.set_num_threads(4)
    torch.manual_seed(1408)
    with np.load(args.observations,allow_pickle=False) as data:
        rgb = torch.from_numpy(data["rgb"]).permute(0,3,1,2).contiguous()
        lidar = torch.from_numpy(data["lidar"])
        truth = data["pose"]
        meta = json.loads(str(data["meta"]))
    start = meta["route_start"]
    train,test,tile_count = split(truth,start)
    labels = torch.from_numpy(np.column_stack((truth[:,:2],np.cos(truth[:,2]),np.sin(truth[:,2]))))
    device = "mps" if torch.backends.mps.is_available() else "cuda" if torch.cuda.is_available() else "cpu"
    encoder = RGB().to(device).eval()
    with torch.no_grad():
        encoded = torch.cat([encoder(x.to(device)).cpu() for x in rgb.split(64)])
    scan = scan_features(lidar)
    report, verified, digests = {}, {}, {}
    verification_rows = np.r_[test, np.arange(start, len(rgb))]
    encoder.cpu()

    for mode, features in (("rgb",encoded),("lidar",scan),("fused",torch.cat((encoded,scan),dim=1))):
        torch.manual_seed(1408)
        head = Regressor(features[train],labels[train])
        optimizer = torch.optim.AdamW(head.parameters(),lr=.0015)
        schedule = torch.optim.lr_scheduler.CosineAnnealingLR(optimizer,65)
        for epoch in range(65):
            for batch in torch.from_numpy(train)[torch.randperm(len(train))].split(128):
                predicted = head(features[batch])
                loss = nn.functional.smooth_l1_loss((predicted-labels[batch])/head.scale,torch.zeros_like(predicted))
                optimizer.zero_grad()
                loss.backward()
                optimizer.step()
            schedule.step()
        head.eval()
        with torch.no_grad():
            predictions = head(features).numpy()
        report[mode] = measure(predictions[test],truth[test])
        print(mode,report[mode],flush=True)

        if mode == "rgb":
            network = nn.Sequential(encoder, head)
            inputs = {"front_rgb": rgb}
        elif mode == "lidar":
            network = nn.Sequential(ScanEncoder(), head)
            inputs = {"lidar_m": lidar}
        else:
            network = Fusion(encoder, head)
            inputs = {"front_rgb": rgb, "lidar_m": lidar}
        filename = "go2-fusion.onnx" if mode == "fused" else f"go2-{mode}.onnx"
        model_path = args.out / filename
        verified[mode] = export_and_check(network, model_path, inputs, verification_rows, predictions)
        digests[mode] = hashlib.sha256(model_path.read_bytes()).hexdigest()

    rgb_pose, lidar_pose = verified["rgb"], verified["lidar"]
    n = len(test)
    check = dict(max_position_delta_m=agreement.POSITION_M, max_heading_delta_deg=agreement.HEADING_DEG,
                 held_out=agreement.evaluate(rgb_pose[:n], lidar_pose[:n], truth[test]),
                 replay=agreement.evaluate(rgb_pose[n:], lidar_pose[n:], truth[start:]))
    poses, agreed_cases = [], []
    for index, row in enumerate(verification_rows):
        camera, lidar = rgb_pose[index], lidar_pose[index]
        sample = dict(sample_id=int(row), truth=truth[row].tolist(), estimate=verified["fused"][index].tolist(),
                      rgb=camera.tolist(), lidar=lidar.tolist(), agreement=agreement.comparison(camera, lidar))
        if index >= n:
            poses.append(sample)
        elif sample["agreement"]["agrees"]:
            sample["rgb_correct"] = bool(agreement.within(*agreement.differences(camera, truth[row])))
            sample["lidar_correct"] = bool(agreement.within(*agreement.differences(lidar, truth[row])))
            agreed_cases.append(sample)
    output = dict(schema="wendy.go2-room-fusion.v1",frame=meta["frame"],room_sha256=meta["room_sha256"],
                  model_sha256=digests["fused"],model_digests=digests,sensor_profile=meta,
                  output_axes=["site X (m)","site Y (m)","cos(yaw)","sin(yaw)"],train_views=len(train),
                  held_out_views=len(test),held_out_tiles=tile_count,simulation=True,physical_validation=False,
                  seconds=time.monotonic()-begun,metrics=report,replay_metrics=measure(predictions[start:],truth[start:]),
                  sensor_agreement=check)
    (args.out/"report.json").write_text(json.dumps(output,indent=2,allow_nan=False)+"\n")
    replay = dict(schema="wendy.go2-sim-replay.v1",source="simulation",frame=meta["frame"],
                  room_sha256=meta["room_sha256"],z=meta["floor_z"]+meta["height_m"],steps=poses,
                  metrics=report["fused"],sensor_agreement=check,held_out_agreements=agreed_cases)
    print(json.dumps(check),flush=True)
    (args.out/"go2-replay.json").write_text(json.dumps(replay,allow_nan=False)+"\n")


if __name__ == "__main__":
    main()
