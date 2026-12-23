package perception

import (
	"bytes"
	"errors"
	"io"
	"net/http"
)

func (a *API) evidence(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	recorder, ok := a.EvidenceStreams[kind]
	if !ok || recorder.Socket == "" {
		fail(w, http.StatusServiceUnavailable, errors.New("evidence stream unavailable"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 160<<10)
	payload, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, err)
		return
	}
	valid := kind == "frames" && r.Header.Get("Content-Type") == "image/jpeg" && len(payload) > 4 && bytes.HasPrefix(payload, []byte{0xff, 0xd8}) && bytes.HasSuffix(payload, []byte{0xff, 0xd9})
	valid = valid || kind == "audio" && r.Header.Get("Content-Type") == "audio/wav" && len(payload) >= 44 && string(payload[:4]) == "RIFF" && string(payload[8:12]) == "WAVE"
	if !valid {
		fail(w, http.StatusBadRequest, errors.New("expected a bounded JPEG keyframe or WAV clip"))
		return
	}
	receipt, err := recorder.RecordEvidence(r.Context(), payload)
	if err != nil {
		a.recordingErrors.Add(1)
		fail(w, http.StatusServiceUnavailable, err)
		return
	}
	cacheErr := a.Store.CacheMedia(kind, payload, a.Now())
	if cacheErr != nil {
		a.archiveErrors.Add(1)
	}
	respond(w, http.StatusOK, map[string]any{"recording": receipt, "archive_cached": cacheErr == nil, "evidence": Evidence{SourceID: "app:" + a.Store.appID + "/" + kind, RecordID: receipt.RecordID, SHA256: receipt.RecordID, Retained: true}})
}

func (a *API) readEvidence(w http.ResponseWriter, r *http.Request) {
	kind, digest := r.PathValue("kind"), r.PathValue("digest")
	if _, err := mediaKey(kind, digest); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	meta, payload, err := a.Store.ReadMedia(kind, digest, a.Now())
	if err != nil {
		fail(w, http.StatusNotFound, err)
		return
	}
	contentType := "image/jpeg"
	if kind == "audio" {
		contentType = "audio/wav"
	}
	respond(w, http.StatusOK, map[string]any{"media": meta, "content_type": contentType, "data": payload})
}
