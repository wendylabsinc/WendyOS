package twin

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLiveRoomPoseSource(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved := room()
	saved.Model = []byte("PK\x03\x04model")
	saved, err = store.Put(saved)
	if err != nil {
		t.Fatal(err)
	}
	id := saved.Site.ID
	frame := id + "/" + saved.Site.ModelRevision
	digest := fmt.Sprintf("%x", sha256.Sum256(saved.Model))
	once := float64(time.Now().Unix()) - 1
	response := ""
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, response) }))
	defer worker.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/rooms/{id}/localization/{reading}", (&Server{Store: store}).roomPoseHandler(worker.URL))
	check := func(suffix, body string, want int) string {
		t.Helper()
		response = body
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, httptest.NewRequest("GET", "/v1/rooms/"+id+"/localization/"+suffix, nil))
		if out.Code != want {
			t.Fatalf("%s: got %d: %s", suffix, out.Code, out.Body.String())
		}
		return out.Body.String()
	}
	preview := fmt.Sprintf(`{"site_id":%q,"coordinate_frame":%q,"model_sha256":%q,"meshes":[1],"go2_replay":{"source":"simulation"},"robot_pose":[1,2,3]}`, id, frame, digest)
	live := check("preview", preview, 200)
	if strings.Contains(live, "go2_replay") || strings.Contains(live, "robot_pose") || !strings.Contains(live, "meshes") {
		t.Fatal(live)
	}
	check("preview", strings.Replace(preview, digest, strings.Repeat("a", 64), 1), 409)
	estimate := fmt.Sprintf(`{"frame":%q,"room_sha256":%q,"status":"estimate","captured_at":%f,"expires_at":%f}`, frame, digest, once, once+8)
	if strings.Contains(check("camera", strings.Replace(estimate, "{", `{"held_out":{"examples":8},`, 1), 200), "held_out") {
		t.Fatal("live camera response included offline evaluation data")
	}
	check("camera", strings.Replace(estimate, frame, frame+"1", 1), 409)
	check("camera", strings.Replace(estimate, fmt.Sprintf("%f", once+8), fmt.Sprintf("%f", once), 1), 503)
	check("camera", "{}", 503)
	check("preview", "broken", 502)
	people := strings.Replace(estimate, `"status":"estimate"`, `"status":"observing","camera":"camera-02","source":"paired-camera","positions":[[1,2,-1.5]]`, 1)
	image := strings.Replace(estimate, `"status":"estimate"`, `"status":"observing","camera":"camera-02","source":"paired-camera","run_id":"run","sequence":0,"preview":"data:image/jpeg;base64,/9j/2Q=="`, 1)
	check("frame", image, 200)
	largeImage := strings.Replace(image, "/9j/2Q==", "/9j/"+strings.Repeat("A", 4<<20)+"2Q==", 1)
	check("frame", largeImage, 200)
	response = image
	head := httptest.NewRecorder()
	mux.ServeHTTP(head, httptest.NewRequest("HEAD", "/v1/rooms/"+id+"/localization/frames", nil))
	if head.Code != 200 || head.Header().Get("Content-Type") != "text/event-stream" || head.Body.Len() != 0 {
		t.Fatal("HEAD opened an observation stream")
	}

	check("frames", strings.Replace(image, `"run_id":"run"`, `"run_id":""`, 1), 502)
	check("frames", strings.Replace(image, `"source":"paired-camera"`, `"source":""`, 1), 502)
	check("frames", strings.Replace(image, `"sequence":0`, `"sequence":-1`, 1), 502)
	check("frames", strings.Replace(image, `"sequence":0,`, "", 1), 502)
	check("frames", strings.Replace(image, digest, strings.Repeat("a", 64), 1), 409)
	check("frames", strings.Replace(image, "/9j/2Q==", strings.Repeat("A", maxRoomCameraFrameBytes), 1), 503)
	check("frame", strings.Replace(image, digest, strings.Repeat("a", 64), 1), 409)
	check("frame", strings.Replace(image, "data:image/jpeg;base64,", "unknown", 1), 502)
	if got := check("people", people, 200); !strings.Contains(got, `"source":"paired-camera"`) {
		t.Fatal(got)
	}
	check("people", strings.Replace(people, "[[1,2,-1.5]]", "[]", 1), 200)
	check("people", strings.Replace(people, "[[1,2,-1.5]]", "[[1,null,-1.5]]", 1), 502)
	check("people", strings.Replace(people, "[[1,2,-1.5]]", "null", 1), 502)
	check("people", strings.Replace(people, digest, strings.Repeat("a", 64), 1), 409)
	check("people", strings.Replace(people, fmt.Sprintf("%f", once+8), fmt.Sprintf("%f", once), 1), 503)
	unsupported := strings.Replace(estimate, `"status":"estimate"`, `"status":"unverified","camera":"camera-02","source":"paired-camera","run_id":"run","sequence":0,"reason_code":"insufficient_scan_matches","reason":"Too few landmarks.","pose":{"x":5},"positions":[[1,2,3]]`, 1)
	for _, path := range []string{"camera", "people"} {
		result := check(path, unsupported, 200)
		if !strings.Contains(result, `"status":"unverified"`) || !strings.Contains(result, `"reason":"Too few landmarks."`) ||
			strings.Contains(result, `"positions"`) || strings.Contains(result, `"pose"`) {
			t.Fatal(result)
		}
		check(path, strings.Replace(unsupported, digest, strings.Repeat("a", 64), 1), 409)
		check(path, strings.Replace(unsupported, fmt.Sprintf("%f", once+8), fmt.Sprintf("%f", once), 1), 503)
		check(path, strings.Replace(unsupported, `"sequence":0,`, "", 1), 502)
	}
	check("frame", unsupported, 503)
	withMode := func(response, mode string) string {
		return strings.Replace(response, "{", fmt.Sprintf(`{"pose_mode":%q,`, mode), 1)
	}
	for _, response := range []string{estimate, unsupported} {
		if result := check("camera", withMode(response, "ml_only"), 200); !strings.Contains(result, `"pose_mode":"ml_only"`) {
			t.Fatal(result)
		}
		check("camera", withMode(response, "unknown"), 502)
	}
	check("people", withMode(people, "ml_only"), 502)
	check("people", withMode(people, "corroborated"), 200)
}
