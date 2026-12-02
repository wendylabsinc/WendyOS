package services

// Tests for the size of a camera node: every app has a size for a camera, the
// one its entitlement states or the default one; the camera is captured at
// the largest among the apps deployed on it; a pixels node is at its own
// app's size, and a node of the camera's own frames at the capture's.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

var (
	szFull       = appconfig.CameraSize{Width: 1920, Height: 1080}
	szFullNative = sharedMode{Width: 1920, Height: 1080, Fourcc: "MJPG", FPS: 30, Format: appconfig.CameraFormatNative, MaxFrameBytes: maxFrameBytes}
	szNative     = sharedMode{Width: 1280, Height: 720, Fourcc: "MJPG", FPS: 30, Format: appconfig.CameraFormatNative, MaxFrameBytes: maxFrameBytes}
)

func szEntitlement(format, size string) []appconfig.Entitlement {
	return []appconfig.Entitlement{{Type: appconfig.EntitlementCamera, Format: format, Size: size}}
}

func szHarness(t *testing.T) (*csHarness, *fakeProducers) {
	t.Helper()
	h := newCSHarness(t, csBrio())
	sfCanDeriveFrames(h.s)
	return h, installFakeProducers(h.s)
}

func (h *csHarness) create(id string, entitlements []appconfig.Entitlement) {
	h.s.CreateCameraShares(context.Background(), id, "sh.wendy."+id, entitlements)
}

func (h *csHarness) onlyRecord(t *testing.T, id string) *shareRecord {
	t.Helper()
	records := h.records(id)
	if len(records) != 1 {
		t.Fatalf("%s has %d records, want 1; logs: %v", id, len(records), h.logs.All())
	}
	return records[0]
}

// One app states 1920x1080 for the camera's own frames and another states
// nothing and reads pictures: the camera is captured at 1920x1080, the first
// app's node is at it, and the second's is at the default size, whichever is
// deployed first.
func TestCameraSize_TwoAppsGetTheSameNodesInEitherOrder(t *testing.T) {
	entitlements := map[string][]appconfig.Entitlement{"cv-a": szEntitlement("native", "1920x1080"), "cv-b": nil}
	for _, order := range [][]string{{"cv-a", "cv-b"}, {"cv-b", "cv-a"}} {
		t.Run("first "+order[0], func(t *testing.T) {
			h, fp := szHarness(t)
			for _, id := range order {
				h.create(id, entitlements[id])
			}
			a, b := h.onlyRecord(t, "cv-a"), h.onlyRecord(t, "cv-b")
			if a.mode != szFullNative || !a.sized || a.size != szFull {
				t.Errorf("cv-a holds %s (size %s, sized %v), want %s", a.mode, a.size, a.sized, szFullNative)
			}
			if b.mode != sfPixelsMode || b.sized || b.appSize() != sfPixelsMode.size() {
				t.Errorf("cv-b holds %s (size %s, sized %v), want the default %s", b.mode, b.appSize(), b.sized, sfPixelsMode)
			}
			if len(h.openedNodes()) != 2 {
				t.Errorf("%d nodes were opened, want one for each app; logs: %v", len(h.openedNodes()), h.logs.All())
			}
			want := "cv-a [format native, stamp time, size 1920x1080] (idle), " +
				"cv-b [format pixels, stamp time] (idle; pictures scaled down from the 1920x1080 the camera is captured at for another app)"
			if got := h.reportOf("/dev/video0")["share_state"]; got != want {
				t.Errorf("share_state = %q\nwant          %q", got, want)
			}
			if v := h.stateFile()["version"]; v != float64(3) {
				t.Errorf("state file version = %v, want 3 while an app states a size", v)
			}

			// Whichever node is read first starts the camera at 1920x1080,
			// and the other joins that capture.
			b.io.(*csNode).send(t, 1)
			if !csWaitFor(2*time.Second, func() bool { return fp.count() == 1 }) {
				t.Fatal("the camera did not start")
			}
			if req := fp.request(0); req.GetWidth() != 1920 || req.GetHeight() != 1080 {
				t.Errorf("the camera was started with %dx%d, want 1920x1080", req.GetWidth(), req.GetHeight())
			}
			a.io.(*csNode).send(t, 1)
			time.Sleep(50 * time.Millisecond)
			if fp.count() != 1 {
				t.Errorf("the second node's read started the camera again: %d captures", fp.count())
			}
			h.s.mu.Lock()
			hub := h.s.hubs["/dev/video0"]
			h.s.mu.Unlock()
			if sizes := hub.statedPictureSizes(); len(sizes) != 1 || sizes[0] != sfPixelsMode.size() {
				t.Errorf("the pixels node asks the hub for pictures at %v, want its own 1280x720", sizes)
			}
		})
	}
}

// Removing the app that asked for more returns the capture to the default
// size. The other app's node of the camera's own frames, which was at the
// larger size, is made again; a pixels node is not touched.
func TestCameraSize_RemovingTheLargerAppReturnsTheCaptureToTheDefault(t *testing.T) {
	h, fp := szHarness(t)
	h.create("cv-b", nil)
	h.create("cv-c", szEntitlement("native", ""))
	pixels, own := h.onlyRecord(t, "cv-b"), h.onlyRecord(t, "cv-c")
	if own.mode != szNative {
		t.Fatalf("cv-c alone holds %s, want %s", own.mode, szNative)
	}

	h.create("cv-a", szEntitlement("native", "1920x1080"))
	larger := h.onlyRecord(t, "cv-c")
	if larger == own || larger.mode != szFullNative || larger.sized || larger.appSize() != szNative.size() {
		t.Fatalf("cv-c holds %s (size %s) after cv-a asked for 1920x1080, want its node made again at %s; logs: %v",
			larger.mode, larger.appSize(), szFullNative, h.logs.All())
	}
	if h.onlyRecord(t, "cv-b") != pixels {
		t.Fatal("cv-b's pixels node was made again")
	}
	const note = "cv-c [format native, stamp time] (idle; larger than this app's 1280x720 because another app on the camera asked for 1920x1080)"
	if got := h.reportOf("/dev/video0")["share_state"]; !strings.Contains(got, note) {
		t.Errorf("share_state = %q, want it to hold %q", got, note)
	}
	pixels.io.(*csNode).send(t, 1)
	if !csWaitFor(2*time.Second, func() bool { return fp.count() == 1 }) {
		t.Fatal("the camera did not start")
	}

	h.s.RemoveCameraShares("cv-a")
	back := h.onlyRecord(t, "cv-c")
	if back == larger || back.mode != szNative {
		t.Fatalf("cv-c holds %s after cv-a was removed, want its node made again at %s; logs: %v", back.mode, szNative, h.logs.All())
	}
	if h.onlyRecord(t, "cv-b") != pixels || pixels.mode != sfPixelsMode {
		t.Fatal("cv-b's pixels node changed")
	}
	if n := h.logged("is made again as 1280x720 MJPG, 30 fps, format native, stamp time"); n != 1 {
		t.Errorf("the node made again was logged %d times; logs: %v", n, h.logs.All())
	}
	// The capture cv-b's node was reading ran at 1920x1080: it is restarted,
	// and the node's pump joins one that names no size.
	if !csWaitFor(2*time.Second, func() bool { return fp.count() == 2 }) {
		t.Fatalf("the capture was not restarted at the default size: %d captures; logs: %v", fp.count(), h.logs.All())
	}
	if req := fp.request(1); req.GetWidth() != 0 || req.GetHeight() != 0 {
		t.Errorf("the camera was started again with %dx%d, want no size", req.GetWidth(), req.GetHeight())
	}
	if v := h.stateFile()["version"]; v == float64(3) {
		t.Errorf("state file is still version 3 with no app stating a size")
	}
}

// An app that states no size is deployed first on a camera that lists 1280x720
// and 1920x1080; then one that states 1920x1080 for the camera's own frames,
// one that reads pictures and one that states 1920x1080 for H.264. Its node
// of the camera's own frames follows the capture to 1920x1080, and comes back
// to 1280x720 once the three are removed, in any order: the size an app
// states is the only thing the capture's size is computed from, never the
// size its node has. An app deployed afterwards is at 1280x720 too. The same
// holds when the agent restarted after the first deploy, whose record then
// came from a state file that writes no size for it.
func TestCameraSize_ANodeMadeLargerForOtherAppsDoesNotKeepTheCaptureLargeOnceTheyAreGone(t *testing.T) {
	others := map[string][]appconfig.Entitlement{"cv-n": szEntitlement("native", "1920x1080"), "cv-x": nil, "cv-h": szEntitlement("h264", "1920x1080")}
	for _, restarted := range []bool{false, true} {
		for _, order := range [][]string{{"cv-n", "cv-x", "cv-h"}, {"cv-h", "cv-n", "cv-x"}, {"cv-x", "cv-h", "cv-n"}} {
			t.Run(fmt.Sprintf("restarted %v, removed %v", restarted, order), func(t *testing.T) {
				h, _ := szHarness(t)
				szCameraLists(t, [2]uint32{1280, 720}, [2]uint32{1920, 1080})
				h.create("cv-p", szEntitlement("native", ""))
				if first := h.onlyRecord(t, "cv-p"); first.mode != szNative {
					t.Fatalf("cv-p alone holds %s, want %s", first.mode, szNative)
				} else if restarted {
					state, err := os.ReadFile(cameraSharesPath)
					if err != nil {
						t.Fatal(err)
					}
					h.s.Shutdown()
					h, _ = szHarness(t)
					szCameraLists(t, [2]uint32{1280, 720}, [2]uint32{1920, 1080})
					h.loop.aux[first.node] = "Brio 101"
					h.writeState(string(state))
					h.s.loadCameraShares()
					h.s.SyncCameraShares(context.Background(), []CameraShareContainer{{ID: "cv-p"}})
					h.create("cv-p", szEntitlement("native", ""))
				}
				for _, id := range []string{"cv-n", "cv-x", "cv-h"} {
					h.create(id, others[id])
				}
				if p, x := h.onlyRecord(t, "cv-p"), h.onlyRecord(t, "cv-x"); p.mode != szFullNative || x.mode != sfPixelsMode || p.appSize() != szNative.size() {
					t.Fatalf("with the three apps cv-p holds %s (size %s) and cv-x %s; logs: %v", p.mode, p.appSize(), x.mode, h.logs.All())
				}
				for _, id := range order {
					h.s.RemoveCameraShares(id)
				}
				if p := h.onlyRecord(t, "cv-p"); p.mode != szNative {
					t.Fatalf("cv-p holds %s once the others are gone, want %s; logs: %v", p.mode, szNative, h.logs.All())
				}
				if capture, shared := h.s.sharedCaptureOf("/dev/video0"); !shared || capture.sized || capture.mode.size() != szNative.size() {
					t.Errorf("capture = %+v, want the default size with no size asked of the camera", capture)
				}
				h.create("cv-q", szEntitlement("native", ""))
				if q := h.onlyRecord(t, "cv-q"); q.mode != szNative {
					t.Errorf("cv-q, deployed afterwards, holds %s, want %s", q.mode, szNative)
				}
				if got, want := h.reportOf("/dev/video0")["share_state"], "cv-p [format native, stamp time] (idle), cv-q [format native, stamp time] (idle)"; got != want {
					t.Errorf("share_state = %q\nwant          %q", got, want)
				}
			})
		}
	}
}

// szEditedState is the state file with its containers edited, as another
// agent could have written it.
func szEditedState(t *testing.T, edit func(shares map[string]map[string]any)) string {
	t.Helper()
	raw, err := os.ReadFile(cameraSharesPath)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	containers := state["containers"].(map[string]any)
	shares := map[string]map[string]any{}
	for id, c := range containers {
		shares[id] = c.(map[string]any)["shares"].([]any)[0].(map[string]any)
	}
	edit(shares)
	for id := range containers {
		if shares[id] == nil {
			delete(containers, id)
		}
	}
	out, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// szRestarted is a new agent that loads state and hears of containers, on a
// camera that lists modes. Every node the state names exists.
func szRestarted(t *testing.T, state string, modes [][2]uint32, containers ...string) *csHarness {
	t.Helper()
	h, _ := szHarness(t)
	szCameraLists(t, modes...)
	for nr := 240; nr <= 255; nr++ {
		if strings.Contains(state, fmt.Sprintf(`"node":%d`, nr)) {
			h.loop.aux[nr] = "Brio 101"
		}
	}
	h.writeState(state)
	h.s.loadCameraShares()
	var listed []CameraShareContainer
	for _, id := range containers {
		listed = append(listed, CameraShareContainer{ID: id})
	}
	h.s.SyncCameraShares(context.Background(), listed)
	return h
}

// An adopted node whose size is not the one the rules give its app today is
// made again, as a deploy or a removal makes one again, and nobody is told to
// redeploy. Here the state file is the one an agent wrote that took the size
// of a node made larger for another app for its app's own: the app states no
// size, its node is at 1920x1080, and no other app is left.
func TestCameraSize_AnAdoptedNodeAtAnotherSizeThanItsAppHasIsMadeAgain(t *testing.T) {
	modes := [][2]uint32{{1280, 720}, {1920, 1080}}
	h, _ := szHarness(t)
	szCameraLists(t, modes...)
	h.create("cv-p", szEntitlement("native", ""))
	h.create("cv-n", szEntitlement("native", "1920x1080"))
	stored := h.onlyRecord(t, "cv-p")
	if stored.mode != szFullNative {
		t.Fatalf("cv-p holds %s beside cv-n, want %s", stored.mode, szFullNative)
	}
	state := szEditedState(t, func(shares map[string]map[string]any) {
		delete(shares, "cv-n")
		delete(shares["cv-p"], "size")
		// A listed size to capture at belongs to a size an app states: on a
		// share that states none it is not read.
		shares["cv-p"]["captureSize"] = "1920x1080"
	})
	h.s.Shutdown()

	h = szRestarted(t, state, modes, "cv-p")
	// A node is made again by storing the new record before the old one is
	// retired, so the container holds both for a moment.
	remade := func() bool {
		records := h.records("cv-p")
		return len(records) == 1 && records[0].mode == szNative
	}
	if !csWaitFor(2*time.Second, remade) {
		t.Fatalf("cv-p holds %s after the restart, want its node made again at %s; logs: %v", h.onlyRecord(t, "cv-p").mode, szNative, h.logs.All())
	}
	h.s.Shutdown() // the check has finished
	p := h.onlyRecord(t, "cv-p")
	if p.node == stored.node || p.sized || p.appSize() != szNative.size() || p.captureSize() != szNative.size() {
		t.Errorf("cv-p's record: node %d (was %d), sized %v, size %s, captured at %s", p.node, stored.node, p.sized, p.appSize(), p.captureSize())
	}
	if n := h.logged("is made again as 1280x720 MJPG, 30 fps, format native, stamp time through " + shareNodePath(p.node) +
		": an earlier agent stored it at another mode than a share made now gets"); n != 1 {
		t.Errorf("the node made again was logged %d times; logs: %v", n, h.logs.All())
	}
	if got, want := h.reportOf("/dev/video0")["share_state"], "cv-p [format native, stamp time] (idle)"; got != want || h.logged("redeploy the app") != 0 {
		t.Errorf("share_state = %q\nwant          %q, and no word of a redeploy; logs: %v", got, want, h.logs.All())
	}
	if capture, _ := h.s.sharedCaptureOf("/dev/video0"); capture.sized || capture.mode.size() != szNative.size() {
		t.Errorf("capture = %+v, want the default size with no size asked of the camera", capture)
	}
}

// The listed size a scaled share is captured at is no size its app states.
// It goes with the share when that is removed, and after a restart it is what
// the camera's listing gives then: a camera that now lists the stated size is
// captured at it, the share keeps its stated size and its node, and the node
// of the camera's own frames beside it is made again at the new capture size.
func TestCameraSize_TheSizeAScaledShareIsCapturedAtIsNotASizeItsAppStates(t *testing.T) {
	modes := [][2]uint32{{1280, 720}, {1920, 1080}}
	deploy := func(t *testing.T) (h *csHarness, scaled *shareRecord) {
		h, _ = szHarness(t)
		szCameraLists(t, modes...)
		h.create("cv-p", szEntitlement("native", ""))
		h.create("cv-x", szEntitlement("", "1600x900"))
		scaled = h.onlyRecord(t, "cv-x")
		if p := h.onlyRecord(t, "cv-p"); p.mode != szFullNative || scaled.captureSize() != szFull || scaled.appSize().String() != "1600x900" {
			t.Fatalf("cv-p holds %s and cv-x %s captured at %s; logs: %v", p.mode, scaled.mode, scaled.captureSize(), h.logs.All())
		}
		return h, scaled
	}
	t.Run("removed", func(t *testing.T) {
		h, _ := deploy(t)
		h.s.RemoveCameraShares("cv-x")
		if p := h.onlyRecord(t, "cv-p"); p.mode != szNative {
			t.Fatalf("cv-p holds %s once cv-x is gone, want %s; logs: %v", p.mode, szNative, h.logs.All())
		}
	})
	t.Run("restarted on a camera that lists the stated size", func(t *testing.T) {
		h, scaled := deploy(t)
		if got := h.stateShares("cv-x")[0]; got["size"] != "1600x900" || got["captureSize"] != "1920x1080" || got["sized"] != true {
			t.Fatalf("cv-x's share in the state file = %v", got)
		}
		state := szEditedState(t, func(map[string]map[string]any) {})
		h.s.Shutdown()

		h = szRestarted(t, state, append(modes, [2]uint32{1600, 900}), "cv-p", "cv-x")
		const want = "cv-p [format native, stamp time] (idle; larger than this app's 1280x720 because another app on the camera asked for 1600x900), " +
			"cv-x [format pixels, stamp time, size 1600x900] (idle)"
		if !csWaitFor(2*time.Second, func() bool { return h.reportOf("/dev/video0")["share_state"] == want }) {
			t.Fatalf("share_state = %q\nwant          %q; logs: %v", h.reportOf("/dev/video0")["share_state"], want, h.logs.All())
		}
		h.s.Shutdown()
		x := h.onlyRecord(t, "cv-x")
		if x.node != scaled.node || x.mode != scaled.mode || !x.sized || x.appSize() != scaled.appSize() || x.captureSize() != x.appSize() {
			t.Errorf("cv-x's record: node %d (was %d), %s, sized %v, size %s, captured at %s", x.node, scaled.node, x.mode, x.sized, x.appSize(), x.captureSize())
		}
		if got := h.stateShares("cv-x")[0]; got["size"] != "1600x900" || got["captureSize"] != nil {
			t.Errorf("cv-x's share in the state file = %v, want its stated size and no size to capture at", got)
		}
		if h.logged("redeploy the app") != 0 {
			t.Errorf("an adopted node was told to redeploy; logs: %v", h.logs.All())
		}
	})
}

// szCameraLists makes the harness's camera list modes alone, in every format.
// Its default size is the largest of them within 1280x720, and the smallest
// when none is.
func szCameraLists(t *testing.T, modes ...[2]uint32) {
	t.Helper()
	prevRaw, prevBest, prevMJPEG, prevCapture := enumerateRawFrameSizes, bestDefaultFrameSizeForDevice, deviceSupportsMJPEGSize, captureSizeFor
	csRestoreStubs(t, func() {
		enumerateRawFrameSizes, bestDefaultFrameSizeForDevice, deviceSupportsMJPEGSize, captureSizeFor = prevRaw, prevBest, prevMJPEG, prevCapture
	})
	usual := modes[0]
	for _, m := range modes {
		fits, usualFits := m[0] <= 1280 && m[1] <= 720, usual[0] <= 1280 && usual[1] <= 720
		if (fits && !usualFits) || (fits == usualFits && (m[0]*m[1] > usual[0]*usual[1]) == fits) {
			usual = m
		}
	}
	enumerateRawFrameSizes = func(string, uint32) [][2]uint32 { return modes }
	bestDefaultFrameSizeForDevice = func(string) (uint32, uint32) { return usual[0], usual[1] }
	captureSizeFor = func(string, uint32, uint32, uint32) (uint32, uint32) { return usual[0], usual[1] }
	deviceSupportsMJPEGSize = func(_ string, w, h uint32) bool { return slices.Contains(modes, [2]uint32{w, h}) }
}

func (h *csHarness) startedAt(t *testing.T, fp *fakeProducers, r *shareRecord) appconfig.CameraSize {
	t.Helper()
	r.io.(*csNode).send(t, 1)
	if !csWaitFor(2*time.Second, func() bool { return fp.count() == 1 }) {
		t.Fatal("the camera did not start")
	}
	return appconfig.CameraSize{Width: fp.request(0).GetWidth(), Height: fp.request(0).GetHeight()}
}

// A camera that lists only 1920x1080 gives an app that states 1280x720 for
// pictures a 1280x720 node: the camera is captured at 1920x1080, the smallest
// size it lists that covers the stated one, and the pictures are scaled down.
// The log and the node's status say so, and an agent restart keeps it.
func TestCameraSize_PicturesOfASizeTheCameraDoesNotListAreScaledDownFromOneThatCoversIt(t *testing.T) {
	h, fp := szHarness(t)
	szCameraLists(t, [2]uint32{1920, 1080})
	h.create("cv-a", szEntitlement("", "1280x720"))
	r := h.onlyRecord(t, "cv-a")
	if r.mode != sfPixelsMode || !r.sized || r.size != sfPixelsMode.size() || r.captureSize() != szFull || r.askedSize != noSize {
		t.Fatalf("record holds %s (size %s, sized %v, captured at %s, asked %q); logs: %v", r.mode, r.size, r.sized, r.captureSize(), r.askedSize, h.logs.All())
	}
	const scaled = "pictures scaled down from 1920x1080, the size the camera is captured at because it does not list 1280x720"
	if n := h.logged("camera share: cv-a shares Brio 101 (/dev/video0) through " + shareNodePath(r.node) +
		" at 1280x720 YUYV, 30 fps, format pixels, stamp time, size 1280x720 (" + scaled + ")"); n != 1 {
		t.Errorf("the scaling was logged %d times; logs: %v", n, h.logs.All())
	}
	if got, want := h.reportOf("/dev/video0")["share_state"], "cv-a [format pixels, stamp time, size 1280x720] (idle; "+scaled+")"; got != want {
		t.Errorf("share_state = %q\nwant          %q", got, want)
	}
	if got := h.reportOf("/dev/video0")["share_sizes"]; got != "1920x1080" {
		t.Errorf("share_sizes = %q, want the one size the camera lists", got)
	}
	state, err := os.ReadFile(cameraSharesPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.startedAt(t, fp, r); got != szFull {
		t.Errorf("the camera was started with %s, want 1920x1080", got)
	}
	h.s.mu.Lock()
	hub := h.s.hubs["/dev/video0"]
	h.s.mu.Unlock()
	if sizes := hub.statedPictureSizes(); len(sizes) != 1 || sizes[0] != sfPixelsMode.size() {
		t.Errorf("the pixels node asks the hub for pictures at %v, want its own 1280x720", sizes)
	}
	h.create("cv-a", szEntitlement("", "1280x720"))
	if h.onlyRecord(t, "cv-a") != r {
		t.Errorf("the container created again got another node")
	}
	h.s.Shutdown()

	h, fp = szHarness(t)
	szCameraLists(t, [2]uint32{1920, 1080})
	h.loop.aux[r.node] = "Brio 101"
	h.writeState(string(state))
	h.s.loadCameraShares()
	h.s.SyncCameraShares(context.Background(), []CameraShareContainer{{ID: "cv-a"}})
	h.create("cv-a", szEntitlement("", "1280x720"))
	adopted := h.onlyRecord(t, "cv-a")
	if adopted.node != r.node || adopted.mode != sfPixelsMode || adopted.captureSize() != szFull || len(h.openedNodes()) != 1 {
		t.Fatalf("adopted node %d holds %s (captured at %s), %d nodes opened; logs: %v", adopted.node, adopted.mode, adopted.captureSize(), len(h.openedNodes()), h.logs.All())
	}
	h.s.checkAdoptedMode(context.Background(), "cv-a", adopted)
	if h.logged("redeploy the app") != 0 {
		t.Errorf("the adopted node was told to redeploy; logs: %v", h.logs.All())
	}
	if got := h.startedAt(t, fp, adopted); got != szFull {
		t.Errorf("after the restart the camera was started with %s, want 1920x1080", got)
	}
}

// Among the sizes that cover a stated one, the camera is captured at the
// smallest of the same aspect ratio, not at a smaller one of another shape,
// and at the largest any of its apps needs captured.
func TestCameraSize_TheCoveringSizeKeepsTheAspectRatioAndTheCaptureIsTheLargestNeeded(t *testing.T) {
	h, fp := szHarness(t)
	szCameraLists(t, [2]uint32{1280, 720}, [2]uint32{1024, 768}, [2]uint32{1920, 1080})
	h.create("cv-a", szEntitlement("", "960x540"))
	r := h.onlyRecord(t, "cv-a")
	want := sharedMode{960, 540, "YUYV", 1920, 30, "pixels", 0}
	if r.mode != want || r.captureSize() != szNative.size() {
		t.Fatalf("record holds %s captured at %s, want %s captured at 1280x720; logs: %v", r.mode, r.captureSize(), want, h.logs.All())
	}
	if capture, _ := h.s.sharedCaptureOf("/dev/video0"); capture.size() != szNative.size() {
		t.Errorf("the capture is asked for %q, want 1280x720", capture.size())
	}
	// An app whose pictures need 1920x1080 captured raises the capture, and
	// a node of the camera's own frames is then at it.
	h.create("cv-b", szEntitlement("", "1600x900"))
	h.create("cv-c", szEntitlement("native", ""))
	if b, c := h.onlyRecord(t, "cv-b"), h.onlyRecord(t, "cv-c"); b.mode.size().String() != "1600x900" || b.captureSize() != szFull || c.mode != szFullNative {
		t.Fatalf("cv-b holds %s captured at %s and cv-c %s; logs: %v", b.mode, b.captureSize(), c.mode, h.logs.All())
	}
	wantState := "cv-a [format pixels, stamp time, size 960x540] (idle; pictures scaled down from the 1920x1080 the camera is captured at for another app), " +
		"cv-b [format pixels, stamp time, size 1600x900] (idle; pictures scaled down from 1920x1080, the size the camera is captured at because it does not list 1600x900), " +
		"cv-c [format native, stamp time] (idle; larger than this app's 1280x720 because another app on the camera asked for 1920x1080)"
	if got := h.reportOf("/dev/video0")["share_state"]; got != wantState {
		t.Errorf("share_state = %q\nwant          %q", got, wantState)
	}
	if got := h.startedAt(t, fp, r); got != szFull {
		t.Errorf("the camera was started with %s, want 1920x1080", got)
	}
}

// H.264 the agent encodes from a webcam's JPEG is made by the derived layer
// too: a stated size the camera does not list is served the same way.
func TestCameraSize_EncodedH264OfASizeTheCameraDoesNotListIsServedFromOneThatCoversIt(t *testing.T) {
	h, fp := szHarness(t)
	szCameraLists(t, [2]uint32{1920, 1080})
	h.create("cv-a", szEntitlement("h264", "1280x720"))
	r := h.onlyRecord(t, "cv-a")
	if r.mode != sfH264Mode || !r.encoded || !r.sized || r.captureSize() != szFull || r.askedSize != noSize {
		t.Fatalf("record holds %s (encoded %v, sized %v, captured at %s, asked %q); logs: %v", r.mode, r.encoded, r.sized, r.captureSize(), r.askedSize, h.logs.All())
	}
	if got := h.startedAt(t, fp, r); got != szFull {
		t.Errorf("the camera was started with %s, want 1920x1080", got)
	}
	h.s.mu.Lock()
	hub := h.s.hubs["/dev/video0"]
	h.s.mu.Unlock()
	if got := hub.statedEncodeSize(); got != sfH264Mode.size() {
		t.Errorf("the h264 node asks the hub's encoder for %s, want 1280x720", got)
	}
}

// A size above 1920x1080, and one no size the camera lists covers, leave the
// app at the default size. Its node is made all the same, and the log and the
// node's status say what was asked and why. A node of the camera's own frames
// is never scaled: a size the camera does not list leaves it at the default
// too, though a larger one is listed.
func TestCameraSize_ASizeThatIsNotServedGivesTheDefaultSizeAndSaysWhy(t *testing.T) {
	const notWhole = "the camera's own frames are not captured whole at 1600x900: " + sfNoOwnFrames + "the camera offers no JPEG at 1600x900"
	for name, tc := range map[string]struct {
		format, size, whyNot string
		modes                [][2]uint32
		mode                 sharedMode
	}{
		"nothing covers it": {"", "1600x900", "the camera lists no JPEG at 1600x900, and none larger within 1920x1080 to scale pictures down from",
			[][2]uint32{{640, 480}, {1280, 720}}, sfPixelsMode},
		"above the limit":         {"", "2000x1200", "a camera node is at most 1920x1080", [][2]uint32{{640, 480}, {1280, 720}, {1920, 1080}}, sfPixelsMode},
		"the camera's own frames": {"native", "1600x900", notWhole, [][2]uint32{{640, 480}, {1280, 720}, {1920, 1080}}, sfNativeMode},
	} {
		t.Run(name, func(t *testing.T) {
			h, fp := szHarness(t)
			szCameraLists(t, tc.modes...)
			h.create("cv-a", szEntitlement(tc.format, tc.size))
			r := h.onlyRecord(t, "cv-a")
			if r.mode != tc.mode || r.sized || r.askedSize.String() != tc.size || r.askedSizeWhyNot != tc.whyNot {
				t.Fatalf("record holds %s (sized %v, asked %q because %q)", r.mode, r.sized, r.askedSize, r.askedSizeWhyNot)
			}
			told := "asked for size " + tc.size + "; serving 1280x720 because " + tc.whyNot
			if n := h.logged("camera share: cv-a: Brio 101 (/dev/video0): " + told); n != 1 {
				t.Errorf("the size not served was warned of %d times; logs: %v", n, h.logs.All())
			}
			if got, want := h.reportOf("/dev/video0")["share_state"], "cv-a [format "+tc.mode.Format+", stamp time] (idle; "+told+")"; got != want {
				t.Errorf("share_state = %q\nwant          %q", got, want)
			}
			if got := h.startedAt(t, fp, r); got != noSize {
				t.Errorf("the camera was started with %s, want no size", got)
			}
			h.create("cv-a", szEntitlement(tc.format, tc.size))
			if h.onlyRecord(t, "cv-a") != r {
				t.Errorf("the container created again got another node")
			}
		})
	}
}

// After an agent restart the records give the same nodes, whichever container
// the agent hears of first, and no app is told to deploy again.
func TestCameraSize_AnAgentRestartAdoptsTheSameNodes(t *testing.T) {
	entitlements := map[string][]appconfig.Entitlement{"cv-a": szEntitlement("native", "1920x1080"), "cv-b": nil, "cv-c": szEntitlement("native", "")}
	ids := []string{"cv-a", "cv-b", "cv-c"}
	type node struct {
		nr          int
		mode        sharedMode
		size        appconfig.CameraSize
		sized, encd bool
	}
	nodesOf := func(h *csHarness) map[string]node {
		nodes := map[string]node{}
		for _, id := range ids {
			for _, r := range h.records(id) {
				nodes[id] = node{r.node, r.mode, r.appSize(), r.sized, r.encoded}
			}
		}
		return nodes
	}
	h, _ := szHarness(t)
	for _, id := range ids {
		h.create(id, entitlements[id])
	}
	before := nodesOf(h)
	if before["cv-a"].mode != szFullNative || before["cv-b"].mode != sfPixelsMode || before["cv-c"].mode != szFullNative || before["cv-c"].size != szNative.size() {
		t.Fatalf("created %+v", before)
	}
	state, err := os.ReadFile(cameraSharesPath)
	if err != nil {
		t.Fatal(err)
	}
	h.s.Shutdown()

	for _, order := range [][]string{{"cv-a", "cv-b", "cv-c"}, {"cv-c", "cv-b", "cv-a"}} {
		t.Run("first "+order[0], func(t *testing.T) {
			h, fp := szHarness(t)
			for _, n := range before {
				h.loop.aux[n.nr] = "Brio 101"
			}
			h.writeState(string(state))
			h.s.loadCameraShares()
			if loaded := nodesOf(h); len(loaded) != 3 || loaded["cv-a"] != before["cv-a"] || loaded["cv-b"] != before["cv-b"] || loaded["cv-c"] != before["cv-c"] {
				t.Fatalf("loaded %+v\nwant   %+v", loaded, before)
			}
			var listed []CameraShareContainer
			for _, id := range order {
				listed = append(listed, CameraShareContainer{ID: id})
			}
			h.s.SyncCameraShares(context.Background(), listed)
			for _, id := range order {
				h.create(id, entitlements[id])
			}
			if after := nodesOf(h); after["cv-a"] != before["cv-a"] || after["cv-b"] != before["cv-b"] || after["cv-c"] != before["cv-c"] {
				t.Fatalf("after adoption and a create of each container: %+v\nwant %+v; logs: %v", after, before, h.logs.All())
			}
			if opened := h.openedNodes(); len(opened) != 3 {
				t.Fatalf("%d nodes were opened, want only the three adopted; logs: %v", len(opened), h.logs.All())
			}
			for _, id := range order {
				h.s.checkAdoptedMode(context.Background(), id, h.onlyRecord(t, id))
			}
			if note := h.reportOf("/dev/video0")["share_state"]; strings.Contains(note, "redeploy") || h.logged("redeploy the app") != 0 {
				t.Errorf("an adopted node was told to redeploy: %q", note)
			}
			h.onlyRecord(t, "cv-b").io.(*csNode).send(t, 1)
			if !csWaitFor(2*time.Second, func() bool { return fp.count() == 1 }) {
				t.Fatal("the camera did not start")
			}
			if req := fp.request(0); req.GetWidth() != 1920 || req.GetHeight() != 1080 {
				t.Errorf("the camera was started with %dx%d, want 1920x1080", req.GetWidth(), req.GetHeight())
			}
		})
	}
}

// A state file from before sizes holds none: its records load at the size of
// their node, with no app stating one.
func TestCameraSize_OlderStateFilesLoad(t *testing.T) {
	for _, version := range []string{"1", "2"} {
		t.Run("version "+version, func(t *testing.T) {
			h := newCSHarness(t, csBrio())
			h.writeState(`{"version":` + version + `,"containers":{"cv-a":{"app":"sh.wendy.cv-a","shares":[` +
				strings.Replace(csStateRecord(csBrio(), "/dev/video0", sfPixelsMode, 254), `"node"`, `"format":"pixels","stamp":"time","node"`, 1) + `]}}}`)
			h.s.loadCameraShares()
			r := h.onlyRecord(t, "cv-a")
			if r.mode != sfPixelsMode || r.sized || r.appSize() != sfPixelsMode.size() || r.askedSize != noSize {
				t.Fatalf("record = %+v; logs: %v", r, h.logs.All())
			}
			if capture, shared := h.s.sharedCaptureOf("/dev/video0"); !shared || capture.sized || capture.mode.size() != sfPixelsMode.size() {
				t.Errorf("capture = %+v, want the default size with no size asked of the camera", capture)
			}
		})
	}
}

// A hardware decoder leaves its pictures in memory of its own, and the
// converter that brings them to system memory is the one element that scales
// them, with the format, width and height all stated: no videoscale reads
// that memory or caps the converter has not fixed. One size goes through one
// converter; several are teed in the decoder's memory with a converter each.
// A software decoder's pictures are scaled by videoscale as before.
func TestCameraSize_AHardwareDecodersConverterScalesThePictures(t *testing.T) {
	layerWith := func(elements ...string) *derivedLayer {
		available := map[string]bool{"gdpdepay": true, "gdppay": true, "h264parse": true}
		for _, element := range elements {
			available[element] = true
		}
		layer, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: agentpb.VideoCodec_VIDEO_CODEC_H264, gstPath: "gst-launch-1.0",
			available: available, width: 1920, height: 1080, framerate: 30})
		if err != nil {
			t.Fatal(err)
		}
		return layer
	}
	const (
		decoded = "-q fdsrc fd=0 ! gdpdepay ! h264parse ! nvv4l2decoder"
		convert = " ! nvvidconv ! video/x-raw,format=I420"
		tee     = " ! tee name=derived"
		branch  = " derived. ! " + rawTapQueue
	)
	pictures := func(fd int) string {
		return fmt.Sprintf(" ! videoconvert ! video/x-raw,format=YUY2 ! gdppay ! fdsink fd=%d", fd)
	}
	hardware := layerWith("nvv4l2decoder", "nvvidconv", "avdec_h264")
	for name, tc := range map[string]struct {
		shape pipelineShape
		want  string
	}{
		"scaled pictures only": {pipelineShape{scaled: "1280x720"},
			decoded + convert + ",width=1280,height=720 ! " + rawTapQueue + pictures(rawTapFD)},
		"unscaled and scaled pictures together": {pipelineShape{pixels: true, scaled: "1280x720"},
			decoded + tee + branch + convert + pictures(rawTapFD) + branch + convert + ",width=1280,height=720" + pictures(rawTapFD+1)},
		"scaled pictures of two sizes": {pipelineShape{scaled: "640x480,1280x720"},
			decoded + tee + branch + convert + ",width=640,height=480" + pictures(rawTapFD) + branch + convert + ",width=1280,height=720" + pictures(rawTapFD+1)},
		"unscaled pictures, as before": {pipelineShape{pixels: true}, decoded + convert + " ! " + rawTapQueue + pictures(rawTapFD)},
	} {
		got := strings.Join(hardware.pipelineArgs(tc.shape)[1:], " ")
		if got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", name, got, tc.want)
		}
		if strings.Contains(got, "videoscale") {
			t.Errorf("%s: videoscale reads a hardware decoder's pictures: %q", name, got)
		}
	}
	software := "-q fdsrc fd=0 ! gdpdepay ! h264parse ! avdec_h264 thread-type=slice ! " + rawTapQueue +
		" ! videoscale ! video/x-raw,width=1280,height=720" + pictures(rawTapFD)
	if got := strings.Join(layerWith("avdec_h264").pipelineArgs(pipelineShape{scaled: "1280x720"})[1:], " "); got != software {
		t.Errorf("software decoder:\ngot  %q\nwant %q", got, software)
	}

	// A pipeline that makes only scaled pictures and produces nothing is not
	// reported as a failure to decode: what failed is told with the size and
	// the decoder.
	scaling := derivedGaveUpMessage(pipelineShape{scaled: "1280x720"}, "nvv4l2decoder", 5, "exit status 1")
	if want := "the pipeline that scales this camera's pictures down to 1280x720 with nvv4l2decoder produced nothing in 5 starts: exit status 1"; scaling != want {
		t.Errorf("message = %q\nwant      %q", scaling, want)
	}
	if got := whyNoDerivedPictures(scaling); got != scaling {
		t.Errorf("reason = %q, want the message as it is", got)
	}
	decoding := derivedGaveUpMessage(pipelineShape{pixels: true, scaled: "1280x720"}, "nvv4l2decoder", 5, "exit status 1")
	if want := "decoding this camera's frames failed: derived frame pipeline produced nothing in 5 starts: exit status 1"; whyNoDerivedPictures(decoding) != want {
		t.Errorf("reason = %q\nwant     %q", whyNoDerivedPictures(decoding), want)
	}
}

// A layer on a 1920x1080 capture scales its pictures once for each distinct
// size its pixel subscribers state, converts none at the capture's size that
// nobody takes, and scales the one encoder's pictures to the largest size an
// encoded subscriber states. The encoder's size follows its preset's rules:
// one below what is called for is restarted at once, one above after the
// idle grace.
func TestCameraSize_TheDerivedLayerScalesOncePerSizeAndTheEncoderFollowsThePreset(t *testing.T) {
	layer, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: videoCodecMJPEG, gstPath: "gst-launch-1.0",
		available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true},
		width:     1920, height: 1080, framerate: 30})
	if err != nil {
		t.Fatal(err)
	}
	hub, cancel := newTestHub(t)
	defer cancel()
	hd, vga := appconfig.CameraSize{Width: 1280, Height: 720}, appconfig.CameraSize{Width: 640, Height: 480}
	for _, size := range []appconfig.CameraSize{hd, vga, hd} {
		if _, _, err := hub.subscribeSized("", pixelFrames, noPreset, size); err != nil {
			t.Fatal(err)
		}
	}
	shape := layer.needs(hub)
	if want := (pipelineShape{scaled: "640x480,1280x720"}); shape != want {
		t.Fatalf("shape for pixel readers at two sizes = %+v, want %+v", shape, want)
	}
	const scaledTo = " ! videoscale ! video/x-raw,width=%d,height=%d ! videoconvert ! video/x-raw,format=YUY2 ! gdppay ! fdsink fd=%d"
	pipeline := strings.Join(layer.pipelineArgs(shape)[1:], " ")
	for i, size := range []appconfig.CameraSize{vga, hd} {
		if branch := fmt.Sprintf(scaledTo, size.Width, size.Height, rawTapFD+i); strings.Count(pipeline, branch) != 1 {
			t.Errorf("child pipeline %q\nwant one branch %q", pipeline, branch)
		}
	}
	if n := strings.Count(pipeline, "videoscale"); n != 2 {
		t.Errorf("child pipeline scales %d times, want once for each distinct size: %q", n, pipeline)
	}

	idEncoded, _, err := hub.subscribeSized("", encodedFrames, noPreset, hd)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := hub.subscribeSized("", encodedFrames, noPreset, vga); err != nil {
		t.Fatal(err)
	}
	encoding := layer.needs(hub)
	if want := (pipelineShape{encode: true, encodeSize: hd, scaled: "640x480,1280x720"}); encoding != want {
		t.Fatalf("shape with H.264 readers at two sizes = %+v, want one encoder at the larger, %+v", encoding, want)
	}
	if pipeline := strings.Join(layer.pipelineArgs(encoding), " "); !strings.Contains(pipeline, "leaky=downstream ! videoscale ! video/x-raw,width=1280,height=720 ! videoconvert ! video/x-raw,format=I420 ! x264enc") {
		t.Errorf("the encoder's pictures are not scaled to 1280x720: %q", pipeline)
	}
	hub.unsubscribe(idEncoded)
	smaller := layer.needs(hub)
	if smaller.encodeSize != vga {
		t.Fatalf("with the larger reader gone the encoder is called for at %s, want 640x480", smaller.encodeSize)
	}
	atCapture := pipelineShape{encode: true}
	for name, c := range map[string]struct {
		running, wanted pipelineShape
		atOnce, grace   bool
	}{
		"a larger size is called for":        {smaller, encoding, true, false},
		"the capture's size is called for":   {encoding, atCapture, true, false},
		"a smaller size is called for":       {encoding, smaller, false, true},
		"a size below the capture's is":      {atCapture, encoding, false, true},
		"the same size is called for":        {encoding, encoding, false, false},
		"nothing is encoded any more":        {encoding, pipelineShape{scaled: encoding.scaled}, false, false},
		"a size joins one that encodes none": {pipelineShape{scaled: encoding.scaled}, encoding, false, false},
	} {
		if got := c.running.encodesSlowerThan(c.wanted); got != c.atOnce {
			t.Errorf("%s: restarted at once = %v, want %v", name, got, c.atOnce)
		}
		if got := c.running.encodesFasterThan(c.wanted); got != c.grace {
			t.Errorf("%s: restarted after the grace = %v, want %v", name, got, c.grace)
		}
	}
	if !(pipelineShape{scaled: "640x480"}).lacksBranchOf(shape) || !shape.hasBranchNotIn(pipelineShape{scaled: "640x480"}) {
		t.Error("a size that joins is not a branch the running pipeline lacks, or one that leaves not a branch it has over")
	}
}

// A recording that runs when a deploy changes the size the camera is captured
// at is reattached to the restarted capture, as after any capture restart,
// and its episode notes the true cause and the new size.
func TestCameraSize_ARunningRecordingNotesWhyItsCaptureRestartedAndAtWhichSize(t *testing.T) {
	h, fp := szHarness(t)
	h.create("cv-b", nil)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				if fp.count() > 0 {
					fp.hub(fp.count() - 1).broadcast(testH264Frame(testRAUFrame))
				}
			}
		}
	}()
	adapter := &cameraDataAdapter{video: h.s}
	_, origin, _, err := data.CaptureReceipt()
	if err != nil {
		t.Fatal(err)
	}
	session := data.CaptureSession{Directory: t.TempDir(), RequestBootNanos: origin}
	capture, err := adapter.startOne(context.Background(), session, data.Source{ID: "v4l2:/dev/video0", Kind: "camera", Detail: "Brio 101"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if req := fp.request(0); fp.count() != 1 || req.GetWidth() != 0 || req.GetHeight() != 0 {
		t.Fatalf("the recording started %d captures, the first with %dx%d; want one that names no size", fp.count(), req.GetWidth(), req.GetHeight())
	}

	h.create("cv-a", szEntitlement("native", "1920x1080"))
	if !csWaitFor(5*time.Second, func() bool { return fp.count() == 2 && hubSubscriberCount(fp.hub(1)) == 1 }) {
		t.Fatalf("the recording did not reattach to a restarted capture: %d captures; logs: %v", fp.count(), h.logs.All())
	}
	if req := fp.request(1); req.GetWidth() != 1920 || req.GetHeight() != 1080 {
		t.Errorf("the capture was restarted with %dx%d, want 1920x1080", req.GetWidth(), req.GetHeight())
	}
	time.Sleep(50 * time.Millisecond)
	results, err := capture.Stop(context.Background())
	if err != nil || len(results) != 1 {
		t.Fatalf("results = %d, err = %v", len(results), err)
	}
	const note = "camera producer was restarted because the size the camera is captured at for the apps that share it changed to 1920x1080; " +
		"this parameter-less capture reattached and continues in a new segment on the new stream"
	if !strings.Contains(results[0].SourceDetail, note) {
		t.Errorf("the episode's note is %q\nwant it to hold %q", results[0].SourceDetail, note)
	}
	if results[0].Count == 0 {
		t.Error("no frames were recorded")
	}
}
