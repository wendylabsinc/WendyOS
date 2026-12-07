"""Bounded CPU recipes. Test episodes never participate in fitting or calibration."""

import copy
import time

import numpy as np

from .contracts import CLASSIFIERS, SCHEMA, Task, canonical, digest, number


RECIPE_VERSION = "wendy.cpu-recipes.v1"


def sigmoid(x):
    return 1. / (1. + np.exp(-np.clip(x, -50., 50.)))


def softmax(x):
    values = np.exp(x - np.max(x, axis=-1, keepdims=True))
    return values / np.sum(values, axis=-1, keepdims=True)


def forward(x, layers):
    for i, layer in enumerate(layers):
        x = x @ layer["weight"] + layer["bias"]
        if i < len(layers) - 1:
            x = np.maximum(x, 0.)
    return x


def _arrays(layers):
    return [{key: np.asarray(value, dtype=np.float64) for key, value in layer.items()} for layer in layers]


def _list_layers(layers):
    return [{key: value.tolist() for key, value in layer.items()} for layer in layers]


def _deadline(started, seconds):
    if time.monotonic() - started > seconds:
        raise TimeoutError("training exceeded its wall-clock budget")


def _fit_network(x, y, validation, dimensions, *, seed, epochs, seconds, ranking=False):
    rng = np.random.default_rng(seed)
    layers = [{"weight": rng.normal(0., np.sqrt(2. / a), (a, b)), "bias": np.zeros(b)}
              for a, b in zip(dimensions, dimensions[1:])]
    first = [{key: np.zeros_like(value) for key, value in layer.items()} for layer in layers]
    second = copy.deepcopy(first)
    best, best_score, best_epoch, step = None, -np.inf, 0, 0
    started = time.monotonic()
    weight = 1.
    if ranking:
        positives = float(y.sum())
        if not 0 < positives < len(y):
            raise ValueError("localization requires matching and nonmatching training candidates")
        weight = (len(y) - positives) / positives
    for epoch in range(epochs):
        order = rng.permutation(len(x))
        for offset in range(0, len(x), 256):
            _deadline(started, seconds)
            batch = order[offset:offset + 256]
            values, pre = [x[batch]], []
            for i, layer in enumerate(layers):
                z = values[-1] @ layer["weight"] + layer["bias"]
                pre.append(z)
                values.append(np.maximum(z, 0.) if i < len(layers) - 1 else z)
            if ranking:
                targets = y[batch, None]
                gradient = (sigmoid(values[-1]) - targets) * np.where(targets, weight, 1.) / len(batch)
            else:
                gradient = softmax(values[-1])
                gradient[np.arange(len(batch)), y[batch]] -= 1.
                gradient /= len(batch)
            grads = [None] * len(layers)
            for i in reversed(range(len(layers))):
                grads[i] = {"weight": values[i].T @ gradient, "bias": gradient.sum(axis=0)}
                if i:
                    gradient = (gradient @ layers[i]["weight"].T) * (pre[i - 1] > 0.)
            step += 1
            for i, layer in enumerate(layers):
                for key in layer:
                    grad = np.clip(grads[i][key], -10., 10.)
                    first[i][key] = .9 * first[i][key] + .1 * grad
                    second[i][key] = .999 * second[i][key] + .001 * grad * grad
                    direction = (first[i][key] / (1. - .9**step)) / (np.sqrt(second[i][key] / (1. - .999**step)) + 1e-8)
                    layer[key] -= .003 * (direction + .001 * layer[key])
        score = validation(layers)
        if score > best_score:
            best, best_score, best_epoch = copy.deepcopy(layers), score, epoch + 1
    return best, {"best_epoch": best_epoch, "selection_score": float(best_score)}


def _support_distance(x, support):
    x = np.atleast_2d(x)
    # Bound temporary allocations even for a large exported dataset.
    result = []
    for begin in range(0, len(x), 128):
        diff = x[begin:begin + 128, None, :] - support[None, :, :]
        result.extend(np.sqrt(np.mean(diff * diff, axis=-1)).min(axis=1))
    return np.asarray(result)


def train(dataset, *, seed=1, epochs=100, max_seconds=30., ridge=.01):
    if type(seed) is not int or not 0 <= seed < 2**32 or type(epochs) is not int or not 1 <= epochs <= 500:
        raise ValueError("invalid seed or epoch budget")
    number(max_seconds, "training seconds", .01, 300.)
    number(ridge, "ridge regularization", 1e-6, 100.)
    started = time.monotonic()
    task, batches = dataset.task, dataset.batches
    training, validation, calibration = (batches[name] for name in ("train", "validation", "calibration"))
    ranking = task.family == "room-localization"
    x = np.concatenate(training.x) if ranking else np.stack(training.x)
    mean, std = x.mean(axis=0), np.maximum(x.std(axis=0), .01)
    x = (x - mean) / std
    normalize = lambda values: (np.asarray(values) - mean) / std
    model = {"schema": SCHEMA + ".model", "recipe": RECIPE_VERSION, "task": task.document(),
             "dataset_sha256": dataset.sha256, "mean": mean.tolist(), "std": std.tolist(),
             "seed": seed, "epochs": epochs, "selection": {}, "threshold": .5}
    if ranking or task.family in CLASSIFIERS:
        if ranking:
            y = np.concatenate(training.y).astype(float)
            def select(layers):
                return np.mean([labels[np.argmax(forward(normalize(values), layers))]
                                for values, labels in zip(validation.x, validation.y)])
            dimensions = (x.shape[1], 64, 32, 1)
        else:
            y = np.asarray(training.y)
            vx, vy = normalize(validation.x), np.asarray(validation.y)
            def select(layers):
                probabilities = softmax(forward(vx, layers))
                return np.log(np.maximum(probabilities[np.arange(len(vy)), vy], 1e-12)).mean()
            dimensions = (x.shape[1], 32, len(task.classes))
        layers, selection = _fit_network(x, y, select, dimensions, seed=seed, epochs=epochs,
                                         seconds=max_seconds, ranking=ranking)
        model.update(kind="mlp", layers=_list_layers(layers), selection=selection)
        if ranking:
            raw = np.array([forward(normalize(row), layers).max() for row in calibration.x])
            correct = np.array([labels[np.argmax(forward(normalize(row), layers))]
                                for row, labels in zip(calibration.x, calibration.y)], dtype=float)
            # Positive slope preserves candidate ordering. Fit only the dedicated calibration split.
            scale, bias = 1., 0.
            for _ in range(500):
                _deadline(started, max_seconds)
                error = sigmoid(raw * scale + bias) - correct
                scale = max(.001, scale - .01 * float(np.mean(error * raw)))
                bias -= .01 * float(error.mean())
            model["calibration"] = {"scale": scale, "bias": bias, "samples": len(correct)}
            model["threshold"] = .9
        else:
            # A confidence threshold, not a claim that the softmax is calibrated.
            model["threshold"] = .6
    elif task.family == "local-dynamics":
        y = np.stack(training.y)
        design = np.column_stack((x, np.ones(len(x))))
        penalty = np.eye(design.shape[1]) * ridge
        penalty[-1, -1] = 0.
        weights = np.linalg.solve(design.T @ design + penalty, design.T @ y)
        model.update(kind="linear", weights=weights.tolist())
        residual = np.abs(np.column_stack((normalize(calibration.x), np.ones(len(calibration.x)))) @ weights - np.stack(calibration.y))
        model["error_p95"] = np.quantile(residual, .95, axis=0).tolist()
    else:
        if len(x) < 3:
            raise ValueError("normal-operation requires at least three approved training samples")
        covariance = np.atleast_2d(np.cov(x.T))
        covariance = .9 * covariance + .1 * np.eye(x.shape[1])
        precision = np.linalg.inv(covariance)
        normal = [row for row, label in zip(calibration.x, calibration.y) if not label]
        if len(normal) < 3:
            raise ValueError("anomaly calibration requires at least three normal samples")
        normalized = normalize(normal)
        scores = np.einsum("ij,jk,ik->i", normalized, precision, normalized) / x.shape[1]
        model.update(kind="gaussian", precision=precision.tolist(),
                     threshold=max(float(np.quantile(scores, .99)) * 1.25, .1))
    _deadline(started, max_seconds)
    support = x[np.linspace(0, len(x) - 1, min(len(x), 128), dtype=int)]
    cx = np.concatenate(calibration.x) if ranking else np.stack(calibration.x)
    if task.family == "normal-operation":
        cx = np.stack([row for row, label in zip(calibration.x, calibration.y) if not label])
    distances = _support_distance(normalize(cx), support)
    model.update(support=support.tolist(), novelty_limit=max(.5, float(np.quantile(distances, .99)) * 1.5),
                 training_seconds=time.monotonic() - started)
    # Serialization also refuses any non-finite result before it becomes an artifact.
    canonical(model)
    return model


class Predictor:
    def __init__(self, model):
        model = copy.deepcopy(model)
        self.document = model
        self.task = Task.parse(model["task"])
        if model.get("schema") != SCHEMA + ".model" or model.get("recipe") != RECIPE_VERSION:
            raise ValueError("unsupported model schema or recipe")
        self.mean = np.asarray(model["mean"], dtype=float)
        self.std = np.asarray(model["std"], dtype=float)
        d = len(self.task.feature_names)
        if self.mean.shape != (d,) or self.std.shape != (d,) or np.any(self.std <= 0.):
            raise ValueError("invalid normalization")
        self.kind = model["kind"]
        expected = "mlp" if self.task.family in CLASSIFIERS or self.task.family == "room-localization" else "linear" if self.task.family == "local-dynamics" else "gaussian"
        if self.kind != expected:
            raise ValueError("model kind does not match task")
        self.support = np.asarray(model["support"], dtype=float)
        if self.support.ndim != 2 or not 1 <= len(self.support) <= 128 or self.support.shape[1] != d:
            raise ValueError("invalid model support")
        number(model["novelty_limit"], "novelty limit", 0., 1e12)
        number(model["threshold"], "threshold", 0., 1e12)
        arrays = [self.mean, self.std, self.support]
        if self.kind == "mlp":
            self.layers = _arrays(model["layers"])
            sizes = (d, 64, 32, 1) if self.task.family == "room-localization" else (d, 32, len(self.task.classes))
            if len(self.layers) != len(sizes) - 1:
                raise ValueError("invalid network depth")
            for layer, a, b in zip(self.layers, sizes, sizes[1:]):
                if set(layer) != {"weight", "bias"} or layer["weight"].shape != (a, b) or layer["bias"].shape != (b,):
                    raise ValueError("invalid network dimensions")
                arrays.extend(layer.values())
            if self.task.family == "room-localization":
                number(model["calibration"]["scale"], "calibration scale", .000001, 1e6)
                number(model["calibration"]["bias"], "calibration bias", -1e6, 1e6)
        elif self.kind == "linear":
            self.weights = np.asarray(model["weights"], dtype=float)
            if self.weights.shape != (d + 1, len(self.task.outputs)):
                raise ValueError("invalid linear dimensions")
            arrays.append(self.weights)
        else:
            self.precision = np.asarray(model["precision"], dtype=float)
            if self.precision.shape != (d, d) or not np.allclose(self.precision, self.precision.T):
                raise ValueError("invalid Gaussian precision")
            if not np.all(np.linalg.eigvalsh(self.precision) > 0.):
                raise ValueError("Gaussian precision must be positive definite")
            arrays.append(self.precision)
        if any(not np.isfinite(a).all() for a in arrays):
            raise ValueError("non-finite model parameters")

    def predict(self, values):
        x = np.asarray(values, dtype=float)
        ranking = self.task.family == "room-localization"
        if (x.ndim != (2 if ranking else 1) or x.shape[-1] != len(self.mean)
                or ranking and not 2 <= len(x) <= 64 or not np.isfinite(x).all()):
            raise ValueError("prediction input shape or values invalid")
        x = (x - self.mean) / self.std
        raw, score = None, None
        if self.kind == "mlp":
            logits = forward(x, self.layers)
            if ranking:
                raw = int(np.argmax(logits))
                cal = self.document["calibration"]
                score = float(sigmoid(logits[raw, 0] * cal["scale"] + cal["bias"]))
                distance = float(_support_distance(x[raw], self.support)[0])
            else:
                probabilities = softmax(logits)
                raw = self.task.classes[int(np.argmax(probabilities))]
                score = float(np.max(probabilities))
                distance = float(_support_distance(x, self.support)[0])
            accepted = score >= self.document["threshold"] and distance <= self.document["novelty_limit"]
            result = {"value": raw if accepted else None, "candidate": raw, "score": score,
                      "uncertainty": max(1. - score, 1. if distance > self.document["novelty_limit"] else 0.),
                      "status": "predicted" if accepted else "unknown", "support_distance": distance}
        elif self.kind == "linear":
            raw = (np.append(x, 1.) @ self.weights).tolist()
            distance = float(_support_distance(x, self.support)[0])
            accepted = distance <= self.document["novelty_limit"]
            result = {"value": raw if accepted else None, "candidate": raw, "status": "predicted" if accepted else "unknown",
                      "uncertainty": min(1., distance / max(self.document["novelty_limit"], 1e-6)),
                      "support_distance": distance, "calibration_error_p95": self.document["error_p95"]}
        else:
            score = float(x @ self.precision @ x / len(x))
            result = {"value": "anomaly" if score > self.document["threshold"] else "normal", "score": score,
                      "status": "predicted", "uncertainty": 0.}
        canonical(result)
        return result


def evaluate(model, batch):
    predictor = Predictor(model)
    outcomes, durations = [], []
    for x in batch.x:
        start = time.perf_counter_ns()
        outcomes.append(predictor.predict(x))
        durations.append((time.perf_counter_ns() - start) / 1e6)
    accepted = np.array([r["status"] == "predicted" for r in outcomes])
    result = {"samples": len(outcomes), "groups": len(set(batch.groups)), "coverage": float(accepted.mean()),
              "cpu_predict_p50_ms": float(np.median(durations)), "cpu_predict_p95_ms": float(np.quantile(durations, .95)),
              "latency_scope": "feature normalization, model inference, and support check; excludes acquisition and feature extraction"}
    task = predictor.task
    if task.family == "local-dynamics":
        error = np.stack([np.asarray(row["candidate"]) - y for row, y in zip(outcomes, batch.y)])
        result.update(rmse=np.sqrt(np.mean(error * error, axis=0)).tolist(),
                      absolute_error_p95=np.quantile(np.abs(error), .95, axis=0).tolist(),
                      accepted_rmse=np.sqrt(np.mean(error[accepted]**2, axis=0)).tolist() if accepted.any() else None)
    else:
        if task.family == "room-localization":
            correct = np.array([y[row["candidate"]] for row, y in zip(outcomes, batch.y)])
            result["proposal_recall"] = float(np.mean([y.any() for y in batch.y]))
        elif task.family == "normal-operation":
            correct = np.array([(row["value"] == "anomaly") == y for row, y in zip(outcomes, batch.y)])
            negatives = np.array([not y for y in batch.y])
            positives = ~negatives
            result["false_alarm_rate"] = float(np.mean(~correct[negatives])) if negatives.any() else None
            result["miss_rate"] = float(np.mean(~correct[positives])) if positives.any() else None
        else:
            correct = np.array([row["candidate"] == task.classes[y] for row, y in zip(outcomes, batch.y)])
            confusion = np.zeros((len(task.classes), len(task.classes)), dtype=int)
            for row, y in zip(outcomes, batch.y):
                confusion[y, task.classes.index(row["candidate"]) ] += 1
            result["confusion_matrix"] = confusion.tolist()
            result["classes"] = list(task.classes)
            result["class_coverage"] = {name: float(accepted[np.asarray(batch.y) == i].mean())
                                         if np.any(np.asarray(batch.y) == i) else None
                                         for i, name in enumerate(task.classes)}
            if task.positive_class:
                negatives = np.array([task.classes[y] != task.positive_class for y in batch.y])
                false_positive = np.array([row["value"] == task.positive_class for row in outcomes]) & negatives
                result["false_positive_rate"] = float(false_positive.sum() / negatives.sum()) if negatives.any() else None
        result.update(accuracy=float(correct.mean()), accepted_accuracy=float(correct[accepted].mean()) if accepted.any() else None,
                      accepted_wrong=int((~correct & accepted).sum()))
    return result


def train_and_evaluate(dataset, **options):
    model = train(dataset, **options)
    return {"schema": SCHEMA + ".candidate", "model": model, "model_sha256": digest(model),
            "validation": evaluate(model, dataset.batches["validation"]),
            "test": evaluate(model, dataset.batches["test"])}
