package perception

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type API struct {
	media           mediaHealthStore
	Store           *Store
	Recorder        Recorder
	Token           string
	Now             func() time.Time
	Sources         func() any
	EvidenceStreams map[string]WendyRecorder
	started         time.Time
	accepted        atomic.Uint64
	recordingErrors atomic.Uint64
	archiveErrors   atomic.Uint64
}

func (a *API) Handler() http.Handler {
	if a.Now == nil {
		a.Now = time.Now
	}
	a.started = a.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusOK, map[string]any{"service": "wendy-perception", "schema": ObservationSchema, "uptime_seconds": a.Now().Sub(a.started).Seconds(), "accepted": a.accepted.Load(), "recording_errors": a.recordingErrors.Load(), "recording_configured": a.Recorder != nil})
	})
	mux.HandleFunc("POST /v1/observations", a.ingest)
	mux.HandleFunc("POST /v1/query", a.readQuery)
	mux.HandleFunc("GET /v1/memory", func(w http.ResponseWriter, r *http.Request) {
		export, err := a.Store.ExportStatus()
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		respond(w, http.StatusOK, map[string]any{"configuration": a.Store.memory, "export": export, "archive_errors": a.archiveErrors.Load()})
	})
	mux.HandleFunc("GET /v1/learning/baseline", a.baseline)
	mux.HandleFunc("POST /v1/learning", a.learn)
	mux.HandleFunc("GET /v1/media", a.mediaHealth)
	mux.HandleFunc("POST /v1/media", a.mediaHealth)
	mux.HandleFunc("POST /v1/evidence/{kind}", a.evidence)
	mux.HandleFunc("GET /v1/evidence/{kind}/{digest}", a.readEvidence)
	mux.HandleFunc("GET /v1/sources", func(w http.ResponseWriter, r *http.Request) {
		var sources any = []any{}
		if a.Sources != nil {
			sources = a.Sources()
		}
		respond(w, http.StatusOK, map[string]any{"sources": sources})
	})
	mux.HandleFunc("GET /v1/state", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, err := queryLimit(q.Get("limit"))
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		rows, err := a.Store.States(Query{Source: q.Get("source"), Entity: q.Get("entity"), Property: q.Get("property"), Origin: q.Get("origin"), Limit: limit}, a.Now())
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		respond(w, http.StatusOK, map[string]any{"states": rows})
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		limit, err := queryLimit(r.URL.Query().Get("limit"))
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		var after uint64
		if raw := r.URL.Query().Get("after"); raw != "" {
			after, err = strconv.ParseUint(raw, 10, 64)
		}
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		rows, err := a.Store.Events(after, limit)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		respond(w, http.StatusOK, map[string]any{"events": rows})
	})
	mux.HandleFunc("PUT /v1/policy", func(w http.ResponseWriter, r *http.Request) {
		var policy Policy
		if err := decode(w, r, &policy); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := a.Store.SetPolicy(policy); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		respond(w, http.StatusOK, policy)
	})
	mux.HandleFunc("PUT /v1/expectation", func(w http.ResponseWriter, r *http.Request) {
		var rule Expectation
		if err := decode(w, r, &rule); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := a.Store.SetExpectation(rule); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		respond(w, http.StatusOK, rule)
	})
	mux.HandleFunc("GET /v1/expectations", func(w http.ResponseWriter, r *http.Request) {
		rows, err := a.Store.Expectations()
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		respond(w, http.StatusOK, map[string]any{"expectations": rows})
	})
	mux.HandleFunc("POST /v1/attention/claim", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			LeaseMS int64    `json:"lease_ms"`
			Channel *Channel `json:"channel,omitempty"`
		}
		if err := decode(w, r, &request); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if request.LeaseMS < 1000 || request.LeaseMS > 300000 {
			fail(w, http.StatusBadRequest, errors.New("lease_ms must be 1000..300000"))
			return
		}
		job, err := a.Store.ClaimAttentionFor(a.Now(), time.Duration(request.LeaseMS)*time.Millisecond, request.Channel)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		respond(w, http.StatusOK, map[string]any{"job": job})
	})
	mux.HandleFunc("POST /v1/attention/complete", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Channel Channel `json:"channel"`
			Lease   string  `json:"lease"`
		}
		if err := decode(w, r, &request); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := a.Store.CompleteAttention(request.Channel, request.Lease, a.Now()); err != nil {
			fail(w, http.StatusConflict, err)
			return
		}
		respond(w, http.StatusOK, map[string]bool{"completed": true})
	})
	concurrent := make(chan struct{}, 8)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.Token != "" && (!strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), []byte(a.Token)) != 1) {
			fail(w, http.StatusUnauthorized, errors.New("authentication required"))
			return
		}
		select {
		case concurrent <- struct{}{}:
			defer func() { <-concurrent }()
		default:
			fail(w, http.StatusServiceUnavailable, errors.New("perception request capacity reached"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Accept is also used by configured source adapters. Success means both the
// Wendy Data journal and the derived state transaction acknowledged the input.
func (a *API) Accept(ctx context.Context, o Observation) error {
	if err := o.Validate(); err != nil {
		return err
	}
	now := a.Now()
	if o.At.After(now.Add(time.Second)) {
		return errors.New("observation acquisition time is in the future")
	}
	if a.Recorder == nil {
		return errors.New("Wendy Data recorder unavailable")
	}
	if _, err := a.Recorder.Record(ctx, o); err != nil {
		a.recordingErrors.Add(1)
		return err
	}
	if _, err := a.Store.Ingest(o, now); err != nil {
		return err
	}
	a.accepted.Add(1)
	return nil
}

func (a *API) ingest(w http.ResponseWriter, r *http.Request) {
	var o Observation
	if err := decode(w, r, &o); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := o.Validate(); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	now := a.Now()
	if o.At.After(now.Add(time.Second)) {
		fail(w, http.StatusBadRequest, errors.New("observation acquisition time is in the future"))
		return
	}
	if a.Recorder == nil {
		fail(w, http.StatusServiceUnavailable, errors.New("Wendy Data recorder unavailable"))
		return
	}
	receipt, err := a.Recorder.Record(r.Context(), o)
	if err != nil {
		a.recordingErrors.Add(1)
		fail(w, http.StatusServiceUnavailable, err)
		return
	}
	result, err := a.Store.Ingest(o, now)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, ErrConflict) {
			code = http.StatusConflict
		}
		if errors.Is(err, ErrCapacity) {
			code = http.StatusInsufficientStorage
		}
		fail(w, code, err)
		return
	}
	a.accepted.Add(1)
	respond(w, http.StatusOK, map[string]any{"recording": receipt, "perception": result})
}

func decode(w http.ResponseWriter, r *http.Request, out any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 32768)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	var trailing any
	if err := d.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("request must contain one JSON value")
	}
	return nil
}

func queryLimit(raw string) (int, error) {
	if raw == "" {
		return 100, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 1000 {
		return 0, errors.New("limit must be 1..1000")
	}
	return n, nil
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func fail(w http.ResponseWriter, status int, err error) {
	respond(w, status, map[string]string{"error": err.Error()})
}
