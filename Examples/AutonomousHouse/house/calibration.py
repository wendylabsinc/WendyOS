"""Local checkerboard calibration. Only a validated fit replaces the lens file."""
import ctypes
from pathlib import Path
import threading
import time

import cv2
import numpy as np
from .landmarks import Solution, save


class Progress(ctypes.Structure):
    _fields_ = [(n, ctypes.c_int32) for n in ('count', 'detection', 'coverage_ready')] + [
        ('revision', ctypes.c_uint64)] + [(n, ctypes.c_double) for n in
        ('x', 'y', 'width', 'height', 'coverage', 'min_x', 'max_x', 'min_y', 'max_y')]


FAILURES = {1: 'Capture at least 12 distinct views.', 3: 'Move the pattern toward the image edges and corners.',
            4: 'The lens fit is poor. Avoid glare and hold the pattern still.',
            5: 'Held-out views did not agree. Add sharp views at different angles.',
            7: 'Add tilted views: left edge closer, right edge closer, then top and bottom.',
            8: 'Add tilted views at several distances to constrain the lens.',
            9: 'Groups of views disagree. Keep the pattern flat and add more varied views.'}


class Calibration:
    def __init__(self, path):
        self.path = Path(path)
        self.lock = threading.RLock()
        self.handle = None
        self.source = None
        self.size = None
        self.worker = None
        self.state = dict(state='idle', views=0, message='Open the pattern on a flat screen or print it, then start calibration.')
        self.lib = ctypes.CDLL('/opt/libhouse-localization.so')
        self.lib.WSScreenLensCreate.restype = ctypes.c_void_p
        self.lib.WSScreenLensDestroy.argtypes = [ctypes.c_void_p]
        self.lib.WSScreenLensAdd.argtypes = [ctypes.c_void_p, np.ctypeslib.ndpointer(dtype=np.uint8, flags='C_CONTIGUOUS'), ctypes.c_int32, ctypes.c_int32]
        self.lib.WSScreenLensAdd.restype = ctypes.c_int32
        self.lib.WSScreenLensGetProgress.argtypes = [ctypes.c_void_p]
        self.lib.WSScreenLensGetProgress.restype = Progress
        self.lib.WSScreenLensSolve.argtypes = [ctypes.c_void_p]
        self.lib.WSScreenLensSolve.restype = Solution

    def snapshot(self):
        return dict(self.state)

    def start(self):
        with self.lock:
            if self.worker and self.worker.is_alive():
                raise ValueError('Lens calculation is already running')
            if self.handle:
                self.lib.WSScreenLensDestroy(self.handle)
            self.handle = self.lib.WSScreenLensCreate()
            if not self.handle:
                raise ValueError('Could not allocate calibration')
            self.source, self.size = None, None
            self.state = dict(state='collecting', views=0, coverage=0., ready=False,
                              message='Show all 7×10 squares and the white border. Hold still, then move and tilt the pattern.')
            return self.snapshot()

    def cancel(self):
        with self.lock:
            if self.worker and self.worker.is_alive():
                raise ValueError('Wait for the lens calculation to finish')
            if self.handle:
                self.lib.WSScreenLensDestroy(self.handle)
            self.handle = None
            self.state = dict(state='idle', views=0, message='Calibration stopped. The saved lens is unchanged.')
            return self.snapshot()

    def observe(self, rgb, source):
        if self.state['state'] != 'collecting':
            return
        with self.lock:
            if self.state['state'] != 'collecting':
                return
            h, w = rgb.shape[:2]
            if self.source and (self.source != source or self.size != (w, h)):
                self.state = dict(self.state, state='failed', message='Camera or resolution changed. Restart calibration.')
                return
            self.source, self.size = source, (w, h)
            gray = np.ascontiguousarray(cv2.cvtColor(rgb, cv2.COLOR_RGB2GRAY))
            count = self.lib.WSScreenLensAdd(self.handle, gray, w, h)
            if count < 0:
                self.state = dict(self.state, state='failed', message='Calibration could not process this frame.')
                return
            p = self.lib.WSScreenLensGetProgress(self.handle)
            message = {0:'Show the entire checkerboard and white border.', 1:'Bring the pattern closer.',
                       2:'Keep the pattern inside the image.', 3:'Move or tilt the pattern to add a distinct view.',
                       4:'View captured. Move and tilt the pattern, then hold still.'}[p.detection]
            if p.count >= 12 and not p.coverage_ready:
                message = 'Show the pattern near all four image corners, keeping its white border visible.'
            ready = p.count >= 12 and bool(p.coverage_ready)
            self.state = dict(state='collecting', views=p.count, coverage=p.coverage, ready=ready,
                              message='Enough coverage to try fitting. More tilted views can still help.' if ready else message)

    def solve(self):
        with self.lock:
            if self.state['state'] != 'collecting' or not self.handle or not self.size:
                raise ValueError('Start calibration and capture views first')
            if not self.state.get('ready'):
                raise ValueError('Capture at least 12 distinct views covering the image corners first')
            self.state = dict(self.state, state='solving', message='Checking the lens against held-out views…')
            self.worker = threading.Thread(target=self._solve, daemon=True, name='camera-calibration')
            self.worker.start()
            return self.snapshot()

    def _solve(self):
        with self.lock:
            try:
                fit = self.lib.WSScreenLensSolve(self.handle)
                if not fit.success:
                    self.state = dict(self.state, state='collecting', message=FAILURES.get(fit.reason, 'Lens calculation failed. Add more views.'))
                    return
                w, h = self.size
                lens = dict(source=self.source, width=w, height=h, measured_calibration=True,
                            intrinsics=[fit.fx, fit.fy, fit.cx, fit.cy], distortion=list(fit.distortion),
                            validation_rms_px=fit.rms, views=fit.matches, calibrated_at=time.time(),
                            provenance='6×9 checkerboard corners; four-fold held-out native validation')
                history = self.path.parent/'camera-calibration'
                history.mkdir(exist_ok=True)
                save(history/(str(time.time_ns())+'.json'), lens)
                save(self.path, lens)
                self.state = dict(state='calibrated', views=fit.matches, validation_rms_px=fit.rms,
                                  message=f'Lens saved on this device. Held-out error {fit.rms:.2f} pixels.')
            except Exception as error:
                self.state = dict(self.state, state='failed', message=str(error))
