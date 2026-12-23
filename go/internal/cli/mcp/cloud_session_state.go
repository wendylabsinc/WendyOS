package mcp

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"google.golang.org/grpc/connectivity"
)

// sessionFingerprint identifies a saved session by the certificate it
// authenticates with, so a sign-in or renewal makes it a different session.
// A session with no certificate has none.
func sessionFingerprint(auth *config.AuthConfig) string {
	if auth == nil || len(auth.Certificates) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(auth.Certificates[0].PemCertificate))
	return hex.EncodeToString(sum[:])
}

// sessionFingerprints is the fingerprint of every session saved in cfg.
func sessionFingerprints(cfg *config.Config) map[string]struct{} {
	out := map[string]struct{}{}
	if cfg == nil {
		return out
	}
	for i := range cfg.Auth {
		if fp := sessionFingerprint(&cfg.Auth[i]); fp != "" {
			out[fp] = struct{}{}
		}
	}
	return out
}

// recordCloudOutcome notes what a Wendy Cloud call made with auth's session
// says about that session: a refusal marks it refused until Cloud accepts it
// again or a sign-in or renewal replaces its certificate. Any other failure,
// such as an unreachable Cloud, says nothing about the session.
//
// wendy_status cannot learn this from the saved certificate: Cloud refuses a
// revoked or signed-out session while its certificate still has hours left.
func (s *mcpServer) recordCloudOutcome(auth *config.AuthConfig, err error) {
	fp := sessionFingerprint(auth)
	if fp == "" {
		return
	}
	if err != nil {
		if code, _ := cloudErrDetail(err); code != errCodeAuthRequired {
			return
		}
	}
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if err == nil {
		delete(s.refusedSessions, fp)
		return
	}
	if s.refusedSessions == nil {
		s.refusedSessions = map[string]struct{}{}
	}
	s.refusedSessions[fp] = struct{}{}
}

// connectionLost reports whether conn's channel has stopped reaching the
// device: its last connection attempt failed, or it was closed. An idle or
// connecting channel is not lost; gRPC idles a healthy unused connection.
func connectionLost(conn *grpcclient.AgentConnection) bool {
	if conn == nil || conn.Conn == nil {
		return false
	}
	switch conn.Conn.GetState() {
	case connectivity.TransientFailure, connectivity.Shutdown:
		return true
	}
	return false
}
