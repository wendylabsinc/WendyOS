# HelloDisplay

Shows a web page full screen on a monitor connected to a WendyOS device, drawn
by the GPU. The page shows its frame rate and the name of the graphics driver.

The container brings its own compositor:
[cage](https://github.com/cage-kiosk/cage) takes the screen and shows one app,
here Chromium. The `display` entitlement gives the container the screen and
the GPU.

## Run with Wendy

```bash
wendy run
```

The app log repeats what the screen shows:

```
HelloDisplay: 60 fps, ANGLE (NVIDIA Corporation, NVIDIA Thor/PCIe, OpenGL ES 3.2)
```

If that line does not appear, or it says `no GPU driver`, the GPU is not used.
On an NVIDIA Jetson, update WendyOS.

## Make it your own

- Put your page in `index.html`, or change the address at the end of the
  `chromium` command in `start.sh`. Chromium runs without its sandbox here, so
  show only pages you trust.
- Do not set `WLR_RENDERER=pixman`. It makes cage draw on the CPU.
