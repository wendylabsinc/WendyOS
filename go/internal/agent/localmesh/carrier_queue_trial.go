package localmesh

import (
	"context"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// nanQueueTrial lets a lab run change carrier admission without rebuilding the
// mesh or reconnecting the measured peer. The packet path never reads the file.
type nanQueueTrial struct {
	enabled atomic.Bool
}

func (n *Node) waitOnNAN() bool {
	if n.waitNANTrial == nil {
		return n.waitNAN
	}
	return n.waitNANTrial.enabled.Load()
}

func startNANQueueTrial(ctx context.Context, path string, initial bool) *nanQueueTrial {
	trial := &nanQueueTrial{}
	trial.enabled.Store(initial)
	trial.refresh(path)
	log.Printf("wendy net NAN queue trial wait=%t", trial.enabled.Load())
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if trial.refresh(path) {
					log.Printf("wendy net NAN queue trial wait=%t", trial.enabled.Load())
				}
			}
		}
	}()
	return trial
}

func (trial *nanQueueTrial) refresh(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4 {
		return false
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	switch strings.TrimSpace(string(value)) {
	case "0":
		return trial.enabled.Swap(false)
	case "1":
		return !trial.enabled.Swap(true)
	default:
		return false
	}
}
