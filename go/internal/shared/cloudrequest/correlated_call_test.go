package cloudrequest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

// correlationServer answers every method with fail (nil = success) and records
// the x-correlation-id each call arrived with.
func correlationServer(t *testing.T, fail error) (*grpc.ClientConn, *[]string) {
	t.Helper()
	var seen []string
	lis := bufconn.Listen(1 << 16)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(stream.Context())
		seen = append(seen, md.Get("x-correlation-id")...)
		if err := stream.RecvMsg(&emptypb.Empty{}); err != nil {
			return err
		}
		if fail != nil {
			return fail
		}
		return stream.SendMsg(&emptypb.Empty{})
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///cloud", append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
	}, CorrelationIDDialOptions()...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, &seen
}

func TestCorrelationIDMarksFailedCloudCall(t *testing.T) {
	conn, seen := correlationServer(t, status.Error(codes.PermissionDenied, "not a member"))
	err := conn.Invoke(context.Background(), "/wendycloud.v2.X/Y", &emptypb.Empty{}, &emptypb.Empty{})
	if len(*seen) != 1 || (*seen)[0] == "" {
		t.Fatalf("server saw x-correlation-id %q, want one id", *seen)
	}
	if got := ErrorCorrelationID(err); got != (*seen)[0] {
		t.Fatalf("ErrorCorrelationID(err) = %q, want the id Cloud logged, %q", got, (*seen)[0])
	}
	// The error reads and classifies exactly as the call's own status.
	if st, _ := status.FromError(err); st.Code() != codes.PermissionDenied || st.Message() != "not a member" {
		t.Fatalf("status = %v %q, want the call's own", st.Code(), st.Message())
	}
	if err.Error() != status.Error(codes.PermissionDenied, "not a member").Error() {
		t.Fatalf("error text changed: %q", err.Error())
	}

	// Streams report their failure from RecvMsg.
	stream, err := conn.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true}, "/wendycloud.v2.X/Z")
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.SendMsg(&emptypb.Empty{})
	_ = stream.CloseSend()
	err = stream.RecvMsg(&emptypb.Empty{})
	if got := ErrorCorrelationID(err); got == "" || got != (*seen)[1] {
		t.Fatalf("stream ErrorCorrelationID(err) = %q, want %q", got, (*seen)[1])
	}
}

// A signed call puts its signed correlation_id in the context first; the
// call must go out under that id, since Cloud refuses a header that differs.
func TestCorrelationIDAdoptsTheCallersID(t *testing.T) {
	conn, seen := correlationServer(t, status.Error(codes.Internal, "boom"))
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-correlation-id", "signed-id")
	err := conn.Invoke(ctx, "/wendycloud.v2.X/Y", &emptypb.Empty{}, &emptypb.Empty{})
	if len(*seen) != 1 || (*seen)[0] != "signed-id" || ErrorCorrelationID(err) != "signed-id" {
		t.Fatalf("server saw %q, ErrorCorrelationID %q; want signed-id once", *seen, ErrorCorrelationID(err))
	}
}

func TestCorrelationIDLeavesSuccessAlone(t *testing.T) {
	conn, _ := correlationServer(t, nil)
	if err := conn.Invoke(context.Background(), "/wendycloud.v2.X/Y", &emptypb.Empty{}, &emptypb.Empty{}); err != nil {
		t.Fatalf("Invoke = %v, want nil", err)
	}
	if ErrorCorrelationID(status.Error(codes.Unavailable, "no id")) != "" {
		t.Fatal("an error from no Cloud call has a correlation id")
	}
}

// HTTP calls to wendy-auth and pki-core carry a lowercase UUID, and each
// refused call's error carries the id of that call: with several calls in
// flight, and whatever succeeds or fails after it.
func TestCorrelationIDTransportMarksEachCallsOwnError(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("x-correlation-id")
		mu.Lock()
		seen[id] = true
		mu.Unlock()
		if r.URL.Path == "/ok" {
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	call := func(path, header string) error {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if header != "" {
			req.Header.Set("x-correlation-id", header)
		}
		resp, err := HTTPClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return Correlate(resp, fmt.Errorf("%s returned %d", path, resp.StatusCode))
		}
		return nil
	}

	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(2)
		go func() { defer wg.Done(); errs[i] = call("/refuse", "") }()
		go func() { defer wg.Done(); _ = call("/ok", "") }()
	}
	wg.Wait()
	ids := map[string]bool{}
	for _, err := range errs {
		id := ErrorCorrelationID(err)
		if _, perr := uuid.Parse(id); perr != nil || id != strings.ToLower(id) || !seen[id] || ids[id] {
			t.Fatalf("refused call's error has id %q: want its own lowercase UUID, sent once", id)
		}
		ids[id] = true
	}
	if err := call("/refuse", "supplied-id"); ErrorCorrelationID(err) != "supplied-id" {
		t.Fatalf("supplied id: error has %q", ErrorCorrelationID(err))
	}
	if ErrorCorrelationID(errors.New("unrelated")) != "" || Correlate(nil, errors.New("x")).Error() != "x" {
		t.Fatal("an error from no call has a correlation id")
	}
}

// A redirect within the host keeps sending an id; a redirect to another host,
// which may be a third party, gets none, nor does any hop after it, even one
// that stays on that other host, and even when the caller supplied the id.
func TestCorrelationIDTransportStaysOnTheRedirectingHost(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	record := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got[name] = r.Header.Get("x-correlation-id")
			mu.Unlock()
		}
	}
	third := http.NewServeMux()
	third.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/b", http.StatusFound) })
	third.HandleFunc("/b", record("other host, second hop"))
	third.HandleFunc("/", record("other host"))
	other := httptest.NewServer(third)
	defer other.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/same", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/landed", http.StatusFound) })
	mux.HandleFunc("/landed", record("same host"))
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) })
	mux.HandleFunc("/chain", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+"/a", http.StatusFound) })
	origin := httptest.NewServer(mux)
	defer origin.Close()

	for _, path := range []string{"/same", "/away", "/chain"} {
		resp, err := HTTPClient.Get(origin.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if got["same host"] == "" || got["other host"] != "" || got["other host, second hop"] != "" {
		t.Fatalf("received ids %q, want one on the same host and none on the other", got)
	}
	req, _ := http.NewRequest(http.MethodGet, origin.URL+"/away", nil)
	req.Header.Set("x-correlation-id", "supplied-id")
	resp, err := HTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got["other host"] != "" {
		t.Fatalf("other host received the supplied id %q", got["other host"])
	}
}

type closeRecorder struct {
	strings.Reader
	closed bool
}

func (c *closeRecorder) Close() error { c.closed = true; return nil }

// The transport's own error closes the request body, as RoundTripper requires.
func TestCorrelationIDTransportClosesTheBodyOnError(t *testing.T) {
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-correlation-id", "not valid!"))
	body := &closeRecorder{}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:1/", body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CorrelationIDTransport(nil).RoundTrip(req); err == nil || !body.closed {
		t.Fatalf("RoundTrip error = %v, body closed = %v; want an error and a closed body", err, body.closed)
	}
}
