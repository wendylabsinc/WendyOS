"""Offline oracle for the owned 320x240 YUYV feed and independent decoded I420 output."""
import hashlib

WIDTH, HEIGHT = 320, 240
# Four vertical bars exchange brightness on every toggle. Each phase has a
# distinct unordered pair, so stale frames from earlier phases cannot satisfy it.
BASE = ((32, 64, 128, 216), (32, 128, 216, 64),
        (64, 216, 32, 128), (216, 64, 128, 32))


def lumas(phase, toggle):
    if phase not in range(4) or toggle not in (0, 1):
        raise ValueError("invalid phase/toggle")
    bars = BASE[phase]
    return tuple(248 - y for y in bars) if toggle else bars


def yuyv(phase, toggle):
    line = b"".join(bytes((y, 128, y, 128)) * (WIDTH // 8) for y in lumas(phase, toggle))
    return line * HEIGHT


def raw_receipt(data, phase, toggle):
    if len(data) != WIDTH * HEIGHT * 2 or data != yuyv(phase, toggle):
        raise ValueError("wrong raw frame size, layout or contents")
    return hashlib.sha256(data).hexdigest()


def decoded_receipt(data, phase, toggle):
    if len(data) != WIDTH * HEIGHT * 3 // 2:
        raise ValueError("partial or oversized I420 frame")
    means = []
    for bar, target in enumerate(lumas(phase, toggle)):
        # Check all 48x208 interior lumas, ignoring lossy edges and chroma padding.
        x = bar * 80 + 16
        samples = b"".join(data[y * WIDTH + x:y * WIDTH + x + 48] for y in range(16, HEIGHT - 16))
        mean = sum(samples) / len(samples)
        if abs(mean - target) > 8 or max(abs(n-target) for n in samples) > 20:
            raise ValueError(f"decoded bar {bar} differs from {target}, mean={mean:.2f}")
        means.append(round(mean, 2))
    return means
