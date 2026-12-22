package plugin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/jaops-space/grafana-yamcs-jaops/pkg/source"
)

// retireViaDispose retires the endpoint the way a replaced or disposed
// endpoint is retired, through its Multiplexer.
func retireViaDispose(endpoint *source.YamcsEndpoint) {
	mux := &source.Multiplexer{
		Hosts:     map[string]*source.YamcsHost{},
		Endpoints: map[string]*source.YamcsEndpoint{"sim": endpoint},
	}
	mux.Dispose()
}

func TestRunDemandsStream_RetiredEndpointExits(t *testing.T) {
	endpoint := buildTestEndpointWithClient(false)
	sender := backend.NewStreamSender(&testStreamPacketSender{})

	done := make(chan error, 1)
	go func() {
		done <- RunDemandsStream(context.Background(), &backend.RunStreamRequest{Path: "req/path"}, sender, endpoint, PluginQuery{})
	}()
	retireViaDispose(endpoint)

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "replaced") {
			t.Fatalf("expected a replaced-endpoint error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("demands stream kept running on a retired endpoint")
	}
}

func TestBeginStreamGuard_RetiredEndpointFailsFast(t *testing.T) {
	endpoint := buildTestEndpointWithClient(false)
	retireViaDispose(endpoint)

	if _, _, _, err := beginStreamGuard(context.Background(), endpoint); err == nil {
		t.Fatal("expected a retired endpoint to refuse new streams")
	}
	if err := endpoint.EnsureReady(); err == nil {
		t.Fatal("expected a retired endpoint not to be ready")
	}
}
