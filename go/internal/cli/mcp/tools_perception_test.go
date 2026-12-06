package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestPerceptionReadUsesFixedReaderAndCurrentConnection(t *testing.T) {
	for _, transport := range []string{"direct", "cloud"} {
		t.Run(transport, func(t *testing.T) {
			called := make(chan *agentpb.ExecContainerRequest_ExecStart, 1)
			fake := &fakeContainerServer{exec: func(stream agentpb.WendyContainerService_ExecContainerServer) error {
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				called <- req.GetStart()
				var q perception.ReadQuery
				if err := json.Unmarshal([]byte(req.GetStart().Command[2]), &q); err != nil {
					return err
				}
				body, _ := json.Marshal(perception.ReadResult{Version: 1, Selection: q, UntrustedObservations: true, Data: map[string]any{"states": []any{}}})
				if err := stream.Send(&agentpb.ExecContainerResponse{ResponseType: &agentpb.ExecContainerResponse_StdoutData{StdoutData: body}}); err != nil {
					return err
				}
				return stream.Send(&agentpb.ExecContainerResponse{ResponseType: &agentpb.ExecContainerResponse_ExitCode{ExitCode: 0}})
			}}
			s := New(&config.Config{}, nil)
			s.SetConn(startFakeContainerServer(t, fake))
			s.SetConnType(transport)
			result, err := s.handlePerceptionRead(context.Background(), callToolReq("perception_read", map[string]any{"mode": "state", "entity": "$(touch should-not-run)"}))
			if err != nil || result.IsError {
				t.Fatal(err, result)
			}
			req := <-called
			if req.AppName != "dev.wendy.perception" || req.Tty || len(req.Command) != 3 || req.Command[0] != "/usr/local/bin/wendy-perception" || req.Command[1] != "--read-query" || !strings.Contains(req.Command[2], "$(touch should-not-run)") {
				t.Fatalf("reader authority changed: %+v", req)
			}
			for _, bad := range []map[string]any{{"mode": "state", "command": "anything"}, {"mode": "state", "limit": 21}, {"mode": "evidence", "id": "wrong"}} {
				result, err := s.handlePerceptionRead(context.Background(), callToolReq("perception_read", bad))
				if err != nil || !result.IsError {
					t.Fatal("bad input accepted", bad)
				}
				select {
				case <-called:
					t.Fatal("invalid query reached container")
				default:
				}
			}
		})
	}
}

func TestPerceptionEvidenceAttachesVerifiedBytesWithoutBase64Text(t *testing.T) {
	var jpegBytes bytes.Buffer
	if err := jpeg.Encode(&jpegBytes, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(jpegBytes.Bytes())
	sha := hex.EncodeToString(sum[:])
	q := perception.ReadQuery{Mode: "evidence", Origin: "replayed", MediaKind: "frames", SHA256: sha}
	result := perception.ReadResult{Version: 1, Selection: q, UntrustedObservations: true, Data: map[string]any{"data": jpegBytes.Bytes(), "content_type": "image/jpeg", "at": time.Now(), "media": perception.ArchivedMedia{Kind: "frames", SHA256: sha, Bytes: jpegBytes.Len()}}}
	raw, _ := json.Marshal(result)
	out, err := perceptionReadResult(raw, q)
	if err != nil || out.IsError {
		t.Fatal(err, out)
	}
	if len(out.Content) != 2 {
		t.Fatal("missing evidence attachment")
	}
	attachment, ok := out.Content[1].(mcpgo.ImageContent)
	if !ok {
		t.Fatalf("not image: %T", out.Content[1])
	}
	text := toolResultText(t, out)
	if strings.Contains(text, attachment.Data) || strings.Contains(text, `"data":"`) {
		t.Fatal("base64 leaked into context")
	}
	q.SHA256 = strings.Repeat("0", 64)
	out, err = perceptionReadResult(raw, q)
	if err != nil || !out.IsError {
		t.Fatal("digest mismatch accepted")
	}
}
