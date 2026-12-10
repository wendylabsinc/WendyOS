package twin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestObjectProposalsRequireIndependentIdentification(t *testing.T) {
	boxes := multipleObjectMatches{{0, .2, .5, .7}, {.7, .3, .3, .6}}
	for _, tc := range []struct {
		name                  string
		descriptions, verdict string
		want                  multipleObjectMatches
		bad                   bool
	}{
		{"absent", `["sofa","exercise ball"]`, `[false,false]`, nil, false},
		{"one confirmed", `["sofa","wastebasket"]`, `[false,true]`, boxes[1:], false},
		{"two confirmed", `["wastebasket","trash can"]`, `[true,true]`, boxes, false},
		{"unknown", `["unknown",""]`, `[true,true]`, nil, false},
		{"missing description", `["wastebasket"]`, `[true]`, nil, true},
		{"missing verdict", `["sofa","wastebasket"]`, `[true]`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := []byte("frame")
			var calls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Messages []struct {
						Content string
						Images  [][]byte
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
					t.Error("invalid inference request")
					return
				}
				msg := body.Messages[0]
				answer := `{"descriptions":` + tc.descriptions + `}`
				if calls == 0 {
					if strings.Contains(msg.Content, "trash bin") || len(msg.Images) != 1 || !bytes.Equal(msg.Images[0], image) {
						t.Error("first pass must identify regions from the frame alone")
					}
				} else {
					if !strings.Contains(msg.Content, "trash bin") || !strings.Contains(msg.Content, tc.descriptions) || len(msg.Images) != 0 {
						t.Error("second pass must compare only the descriptions and request")
					}
					answer = `{"matches":` + tc.verdict + `}`
				}
				calls++
				json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": answer}})
			}))
			defer srv.Close()
			v := visionModel{client: srv.Client(), url: srv.URL, model: "local"}
			box, seen, err := v.verifyObjects(t.Context(), image, boxes, "trash bin")
			var got multipleObjectMatches
			if errors.As(err, &got) {
				err = nil
			} else if seen {
				got = append(got, box)
			}
			if (err != nil) != tc.bad || !slices.Equal(got, tc.want) {
				t.Fatalf("boxes %v, error %v", got, err)
			}
		})
	}
}
