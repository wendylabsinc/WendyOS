package perception

import (
	"errors"
	"math"
	"net/http"
	"sync"
	"time"
)

type MediaHealth struct {
	Epoch      string             `json:"epoch"`
	State      string             `json:"state"`
	ReceivedAt time.Time          `json:"received_at"`
	Statistics map[string]float64 `json:"statistics"`
}

type mediaHealthStore struct {
	mu     sync.Mutex
	latest MediaHealth
}

func (a *API) mediaHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var report struct {
			Epoch      string             `json:"epoch"`
			State      string             `json:"state"`
			Statistics map[string]float64 `json:"statistics"`
		}
		if err := decode(w, r, &report); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if report.Epoch == "" || len(report.Epoch) > 128 || len(report.Statistics) > 64 || report.State != "starting" && report.State != "running" && report.State != "stopped" && report.State != "failed" {
			fail(w, http.StatusBadRequest, errors.New("invalid media health report"))
			return
		}
		for key, value := range report.Statistics {
			if key == "" || len(key) > 128 || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
				fail(w, http.StatusBadRequest, errors.New("invalid media statistic"))
				return
			}
		}
		a.media.mu.Lock()
		a.media.latest = MediaHealth{Epoch: report.Epoch, State: report.State, Statistics: report.Statistics, ReceivedAt: a.Now()}
		a.media.mu.Unlock()
	}
	a.media.mu.Lock()
	result := a.media.latest
	a.media.mu.Unlock()
	if result.Epoch == "" {
		result.State = "not_reporting"
	} else if a.Now().Sub(result.ReceivedAt) > 30*time.Second {
		result.State = "stale"
	}
	respond(w, http.StatusOK, result)
}
