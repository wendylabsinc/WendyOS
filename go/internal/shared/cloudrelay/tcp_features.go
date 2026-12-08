package cloudrelay

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
)

const (
	tcpFeatureTTL = 10 * time.Second
	// TCPFeatureTimeout bounds one GetAgentVersion capability probe.
	TCPFeatureTimeout = 2 * time.Second
)

type TCPFeatures struct {
	Last  atomic.Pointer[TCPFeatureObservation]
	probe singleflight.Group
}

type TCPFeatureObservation struct {
	HalfClose, Mux bool
	Expires        time.Time
}

// TCPFlow is what a device's agent supports for a raw TCP flow.
type TCPFlow struct {
	HalfClose bool
	// Mux: the agent advertises TCPMuxFeature, so the flow is opened with
	// OpenRawTCP.
	Mux bool
}

func (o *TCPFeatureObservation) fresh() bool {
	return o != nil && time.Now().Before(o.Expires)
}

type tcpFeatureProbeKey struct{}

// WithTCPFeatureProbe uses an existing management channel to refresh
// capabilities when a TCP flow opens. The dialer reads only its own scoped
// observation, which the management channel's GetAgentVersion can populate.
func WithTCPFeatureProbe(ctx context.Context, probe func(context.Context) error) context.Context {
	return context.WithValue(ctx, tcpFeatureProbeKey{}, probe)
}

func (f *TCPFeatures) ObserveVersion(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoke(ctx, method, req, reply, cc, opts...)
	if method == agentpb.WendyAgentService_GetAgentVersion_FullMethodName {
		version, _ := reply.(*agentpb.GetAgentVersionResponse)
		f.Last.Store(&TCPFeatureObservation{
			HalfClose: err == nil && slices.Contains(version.GetFeatureset(), TCPHalfCloseFeature),
			Mux:       err == nil && slices.Contains(version.GetFeatureset(), TCPMuxFeature),
			Expires:   time.Now().Add(tcpFeatureTTL),
		})
	}
	return err
}

// TODO(2026-11-23): Make half-close unconditional once enough devices have
// upgraded that every supported agent, including rollback targets, can drain
// its final response after receiving caller EOF.
func (f *TCPFeatures) Flow(ctx context.Context, agent agentpb.WendyAgentServiceClient) TCPFlow {
	if ctx.Err() != nil {
		return TCPFlow{}
	}
	if observation := f.Last.Load(); observation.fresh() {
		return TCPFlow{observation.HalfClose, observation.Mux}
	}
	result := f.probe.DoChan("", func() (any, error) {
		if observation := f.Last.Load(); observation.fresh() {
			return TCPFlow{observation.HalfClose, observation.Mux}, nil
		}
		// The channel owns this bounded probe. One socket abandoning its
		// dial should not cut the check short for the other waiting sockets.
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), TCPFeatureTimeout)
		defer cancel()
		var err error
		if probe, ok := ctx.Value(tcpFeatureProbeKey{}).(func(context.Context) error); ok {
			err = probe(probeCtx)
		} else {
			_, err = agent.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
		}
		observation := f.Last.Load()
		if observation.fresh() {
			if err != nil || probeCtx.Err() != nil {
				return TCPFlow{}, nil
			}
			return TCPFlow{observation.HalfClose, observation.Mux}, nil
		}
		// The shared probe may have reached another credential or asset binding,
		// or failed before invoking an RPC. Throttle retries in this scope.
		f.Last.CompareAndSwap(observation, &TCPFeatureObservation{Expires: time.Now().Add(tcpFeatureTTL)})
		return TCPFlow{}, nil
	})
	select {
	case <-ctx.Done():
		return TCPFlow{}
	case r := <-result:
		return r.Val.(TCPFlow)
	}
}
