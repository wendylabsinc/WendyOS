package chairsurvey

import (
	"testing"
	"time"
)

func TestAssociationAcrossHeadings(t *testing.T) {
	at := time.Unix(10, 0)
	for _, tc := range []struct {
		name     string
		views    [][]*Point
		count    int
		resolved bool
	}{
		{"neighbor revisited", [][]*Point{{{X: 2}, {X: 2.58}}, {{X: 2.54}}}, 2, true},
		{"two tracks compete", [][]*Point{{{X: 2}, {X: 2.32}}, {{X: 2.15}}}, 2, false},
		{"two detections claim one track", [][]*Point{{{X: 2}}, {{X: 2.03}, {X: 2.07}}}, 2, false},
		{"drift between views", [][]*Point{{{X: 2}}, {{X: 2.21}}, {{X: 2.4}}}, 1, false},
		{"missing depth", [][]*Point{{{X: 2}}, {{X: 4}, nil}}, 2, false},
		{"clear separation", [][]*Point{{{X: 2}}, {{X: 4}}, {{X: 2.1}}}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var survey Survey
			for i, points := range tc.views {
				survey.Observe(View{SeenAt: at.Add(time.Duration(i) * time.Second), Frame: "room", Positions: points})
			}
			got := survey.Result("chair")
			if got.Visible != tc.count || got.Resolved != tc.resolved || (!got.Resolved && len(got.Positions) != 0) {
				t.Fatalf("%+v", got)
			}
		})
	}
	var survey Survey
	survey.Observe(View{SeenAt: at, Frame: "room-a", Positions: []*Point{{X: 2}}})
	survey.Observe(View{SeenAt: at.Add(time.Second), Frame: "room-b", Positions: []*Point{{X: 2}}})
	if got := survey.Result("chair"); got.Frame != "" || got.Resolved {
		t.Fatal("cross-room survey", got)
	}
}
