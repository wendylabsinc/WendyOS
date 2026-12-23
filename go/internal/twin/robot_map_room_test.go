package twin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type surveyTestOwner struct {
	*activeOwnerTest
	scan            uint64
	blocked, noScan bool
}

func (o *surveyTestOwner) SurveyScan(after time.Time) (uint64, []sitenav.Vertex, error) {
	if o.noScan {
		return 0, nil, errors.New("no scan")
	}
	if (o.scan == 0) != after.IsZero() {
		return 0, nil, errors.New("wrong settling boundary")
	}
	o.scan++
	return o.scan, []sitenav.Vertex{{X: float64(o.scan)}}, nil
}
func (o *surveyTestOwner) DiscoveryStep(sequence uint64) error {
	if o.blocked {
		return twinrobot.ErrDiscoveryBlocked
	}
	return o.activeOwnerTest.DiscoveryStep(sequence)
}
func TestRoomSurveySavesViewsToSeparateRoomOnce(t *testing.T) {
	for _, tc := range []struct {
		name            string
		blocked, noScan bool
		points          int
		state           string
	}{
		{"complete", false, false, 4, "completed"}, {"blocked", true, false, 1, "failed"}, {"missing first scan", false, true, 0, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, session, base, q, _ := activeFixture(t)
			base.matchAfterMove = true
			owner := &surveyTestOwner{activeOwnerTest: base, blocked: tc.blocked, noScan: tc.noScan}
			q.Action = "map_room"
			begin := func(ctx context.Context, _ robotControl) (activeSearchOwner, error) {
				owner.ctx = ctx
				return owner, nil
			}
			w := activeCommandCall(s, context.Background(), begin, q)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"running"`) {
				t.Fatal(w.Body.String())
			}
			waitSetupCondition(t, func() bool { return activeReceipt(session, q.RequestID).State != "running" })
			result := activeReceipt(session, q.RequestID)
			if result.State != tc.state {
				t.Fatal(result)
			}
			retry := activeCommandCall(s, context.Background(), func(context.Context, robotControl) (activeSearchOwner, error) {
				t.Fatal("replayed mapping")
				return nil, nil
			}, q)
			if retry.Code != 200 || !strings.Contains(retry.Body.String(), result.Message) {
				t.Fatal(retry.Body.String())
			}
			rooms, err := s.Store.List()
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, room := range rooms {
				saved, err := s.Store.State(room.Site.ID)
				if err != nil {
					t.Fatal(err)
				}
				if saved.Site.Name == "Office" {
					if len(saved.Points) > 0 {
						t.Fatal("existing map changed")
					}
					continue
				}
				count++
				if len(saved.Points) != tc.points || !strings.Contains(result.Message, saved.Site.Name) {
					t.Fatal(saved.Site.Name, result.Message, len(saved.Points))
				}
			}
			if (tc.points == 0 && count != 0) || (tc.points > 0 && count != 1) {
				t.Fatal(count)
			}
		})
	}
}
