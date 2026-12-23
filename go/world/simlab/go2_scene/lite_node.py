"""Run a XIAO ESP32-S3 Wendy Lite build with the room camera on its DVP bus."""
import argparse
import hashlib
import json
import os
import re
import secrets
import shutil
import socket
import struct
import subprocess
import tempfile
import threading
import time
from contextlib import contextmanager
from pathlib import Path

PINS = {"XCLK": 10, "VSYNC": 38, "HREF": 47, "PCLK": 13, "SIOD": 40, "SIOC": 39,
            "D7": 48, "D6": 11, "D5": 12, "D4": 14, "D3": 16, "D2": 18, "D1": 17, "D0": 15}


def firmware_files(directory):
    directory = Path(directory).expanduser().resolve()
    for flash, elf in (("flash.bin", "firmware.elf"), ("blank-flash.bin", "build/wendy_mcu.elf")):
        if (directory / flash).is_file() and (directory / elf).is_file():
            return directory / flash, directory / elf
    raise ValueError(f"{directory} needs flash.bin and firmware.elf, or blank-flash.bin and build/wendy_mcu.elf")


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def efuses(entity_id):
    # ESP32-S3 QEMU eFuse file: BLK1's first six bytes hold MAC_FACTORY reversed.
    mac = b"\x02" + hashlib.sha256(entity_id.encode()).digest()[:5]
    image = bytearray(336)
    image[24:30] = reversed(mac)
    struct.pack_into("<I", image, 64, 1)  # BLK2 BLK_VERSION_MAJOR calibration
    return mac.hex(":"), image


def probe_uart(endpoint, timeout=10):
    """Check Wendy Lite's DLE echo mode, then give the console back to the client."""
    host, port = endpoint.split(":")
    if host != "127.0.0.1":
        raise ValueError("expected a scene UART endpoint on 127.0.0.1")
    with socket.create_connection((host, int(port)), timeout=timeout) as uart:
        deadline = time.monotonic() + timeout
        uart.settimeout(.1)
        while time.monotonic() < deadline:
            nonce = secrets.token_hex(16).encode()
            uart.sendall(b"\x10" * 4 + b"e" + b" " * 16 + nonce)
            received = b""
            until = min(deadline, time.monotonic() + .45)
            while time.monotonic() < until:
                try:
                    chunk = uart.recv(8192)
                except TimeoutError:
                    continue
                if not chunk:
                    raise RuntimeError("emulator UART closed during firmware probe")
                received = (received + chunk)[-16384:]
                if nonce in received:
                    uart.sendall(b"\x10c")
                    return "WendyCom UART echo"
    raise RuntimeError(f"Wendy Lite firmware did not answer on {endpoint}")


def camera_command(endpoint, command):
    with socket.create_connection(("127.0.0.1", endpoint), timeout=2) as sock:
        sock.sendall(command.encode() + b"\n")
        with sock.makefile("rb") as response:
            line = response.readline(4096).decode().strip()
    if not (line == "ok" or line.startswith("ok ")):
        raise RuntimeError(f"emulated OV2640 refused {command}: {line}")
    return line


def wait_endpoints(process, log):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline and process.poll() is None:
        if log.is_file():
            data = log.read_text(errors="replace")
            uart = re.search(r"UART TCP server listening on (127\.0\.0\.1:\d+)", data)
            camera = re.search(r"control channel listening on 127\.0\.0\.1:(\d+)", data)
            if uart and camera:
                return uart[1], int(camera[1])
        time.sleep(.05)
    raise RuntimeError(f"ESP emulator did not open its UART and camera control sockets. See {log.parent}")


def jpeg_dimensions(port):
    fmt = camera_command(port, "part camera video-format")
    match = re.fullmatch(r"ok (\d+) (\d+) JPEG [\d.]+", fmt)
    if not match:
        return None
    width, height = map(int, match.groups())
    if not width or not height:
        return None
    if width > 1600 or height > 1200:
        raise ValueError(f"invalid OV2640 dimensions {fmt}")
    return width, height


def camera_dimensions(port):
    deadline = time.monotonic() + 12
    while time.monotonic() < deadline:
        size = jpeg_dimensions(port)
        if size:
            return size
        time.sleep(.1)
    raise RuntimeError("firmware did not configure the OV2640 for JPEG capture")


def frame_revision(frame):
    info = frame.stat()
    return info.st_ino, info.st_size, info.st_mtime_ns


def update_camera(frame, directory, size, port):
    from PIL import Image
    pending = directory / "pending.jpg"
    with Image.open(frame) as image:
        image.convert("RGB").resize(size, Image.Resampling.BILINEAR).save(pending, quality=86)
    pending.replace(directory / "camera.jpg")
    # The emulator resolves filenames relative to its private working directory.
    camera_command(port, "part camera video camera.jpg")


@contextmanager
def lite_node(entity_id, firmware, input_dir, state_dir, emulator=None, *, register_probe=None):
    """Yield a running UART endpoint and the paths of this boot's files."""
    firmware = firmware or os.getenv("WENDY_SIM_LITE_FIRMWARE")
    if not firmware:
        raise ValueError("supply a Wendy Lite firmware directory or set WENDY_SIM_LITE_FIRMWARE")
    flash, elf = firmware_files(firmware)
    emulator = emulator or os.getenv("WENDY_SIM_ESP_EMULATOR") or shutil.which("esp-emu")
    if not emulator:
        raise ValueError("set WENDY_SIM_ESP_EMULATOR to the esp-emu executable")
    emulator = Path(emulator).expanduser().resolve(strict=True)
    part = Path(os.getenv("WENDY_SIM_LITE_CAMERA") or emulator.with_name("ov2640.wasm")).expanduser()
    if not part.is_file():
        raise ValueError("place ov2640.wasm from the esp-emu examples beside esp-emu or set WENDY_SIM_LITE_CAMERA")
    frame = (Path(input_dir) / "frame.jpg").resolve(strict=True)
    root = Path(state_dir).resolve()
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    directory = Path(tempfile.mkdtemp(prefix="lite-boot-", dir=root))
    private_flash = directory / "flash.bin"
    shutil.copyfile(flash, private_flash)
    flash_digest = digest(private_flash)
    private_elf = directory / "firmware.elf"
    shutil.copyfile(elf, private_elf)
    shutil.copyfile(part, directory / "ov2640.wasm")
    mac, fuses = efuses(entity_id)
    (directory / "efuse.bin").write_bytes(fuses)
    (directory / "board.json").write_text(json.dumps({"parts": {"camera": {"module": "ov2640.wasm", "pins": PINS}}}))
    log = directory / "emulator.log"
    command = [str(emulator), "--chip", "esp32s3", "--firmware", str(private_flash), "--elf", str(private_elf),
               "--efuse", "efuse.bin", "--save-state", "--psram-size", "8M", "--net", "user,restrict=yes",
               "--cosim-board", "board.json", "--console", "uart0", "--uart-tcp", "127.0.0.1:0",
               "--control-tcp", "127.0.0.1:0", "--log-file", str(log), "--log-color", "never"]
    stop = threading.Event()
    worker = None
    failure = []
    with (directory / "console.log").open("wb") as console:
        process = subprocess.Popen(command, cwd=directory, stdin=subprocess.DEVNULL, stdout=console,
                                   stderr=subprocess.STDOUT, env=dict(os.environ, ESP_EMU_DISABLE_AUTOUPDATES="1"))
        try:
            uart, camera = wait_endpoints(process, log)
            probe = probe_uart(uart)
            size = camera_dimensions(camera)
            first = frame_revision(frame)
            update_camera(frame, directory, size, camera)

            def refresh():
                last = (first, size)
                try:
                    while not stop.wait(.1):
                        if process.poll() is not None:
                            raise RuntimeError(f"ESP emulator exited with status {process.returncode}")
                        # A native app OTA reboots the board. Its camera driver
                        # may select a new resolution or leave the sensor idle.
                        current_size = jpeg_dimensions(camera)
                        current = (frame_revision(frame), current_size)
                        if current != last and current_size:
                            update_camera(frame, directory, current_size, camera)
                        last = current
                except Exception as exc:  # noqa: BLE001 - relay worker failures to the session owner
                    failure.append(exc)

            worker = threading.Thread(target=refresh, name=f"camera-{entity_id}")
            worker.start()
            version = re.search(r"App wendy_mcu (\S+) from flash", log.read_text(errors="replace"))

            def check():
                if failure:
                    raise RuntimeError(f"{entity_id} camera failed") from failure[0]
                if process.poll() is not None:
                    raise RuntimeError(f"{entity_id} emulator stopped early")

            if register_probe is not None:
                register_probe(check)
            yield {"entity": entity_id, "pid": process.pid, "endpoint": uart, "uart_endpoint": uart,
                   "transport": "WendyCom on emulated UART0", "readiness": probe, "mac": mac,
                   "firmware_sha256": flash_digest, "elf_sha256": digest(private_elf),
                   "version": version[1] if version else None, "state_dir": str(directory),
                   "flash": str(private_flash), "emulator_log": str(log), "sensor_model": "OV2640 DVP",
                   "camera_size": list(size), "camera_input": str(frame)}
            check()
        finally:
            stop.set()
            if worker:
                worker.join()
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description="Send a WendyCom echo challenge to a scene UART endpoint.")
    parser.add_argument("uart_endpoint", help="127.0.0.1:PORT from the running entity")
    print(probe_uart(parser.parse_args().uart_endpoint))
