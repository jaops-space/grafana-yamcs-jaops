package plugin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/gorilla/mux"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/instancemgmt"
	"github.com/grafana/grafana-plugin-sdk-go/backend/resource/httpadapter"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"github.com/jaops-space/grafana-yamcs-jaops/pkg/config"
	"github.com/jaops-space/grafana-yamcs-jaops/pkg/source"
	"github.com/jaops-space/grafana-yamcs-jaops/pkg/utils/exception"
)

// NewDatasource creates a new Datasource instance. Each instance gets its own
// Multiplexer so that different datasource configurations do not collide.
func NewDatasource(ctx context.Context, settings backend.DataSourceInstanceSettings) (instancemgmt.Instance, error) {

	var datasource Datasource

	cfg, secure, err := config.ExtractConfig(settings)
	if err != nil {
		return nil, exception.Wrap("Error loading plugin configuration", "CONFIGURATION_LOAD_ERROR", err)
	}
	for hostID, host := range cfg.Hosts {
		if err := host.Validate(cfg); err != nil {
			return nil, exception.Wrap(
				fmt.Sprintf("Invalid Yamcs host configuration %q", hostID),
				"HOST_CONFIGURATION_INVALID",
				err,
			)
		}
	}
	opts, err := settings.HTTPClientOptions(ctx)
	if err != nil {
		return nil, exception.Wrap("Error loading datasource HTTP options", "HTTP_OPTIONS_ERROR", err)
	}
	datasource.httpClientOptions = &opts

	// Create a per-instance multiplexer so different datasource instances
	// do not share state or collide with each other.
	multiplexer, err := source.NewMultiplexerWithContext(ctx, cfg, secure, opts)
	if err != nil {
		return nil, err
	}
	datasource.multiplexer = multiplexer

	// Kick off each host's background connection manager. This returns
	// immediately - hosts connect (and their endpoints get resolved/
	// subscribed) asynchronously as each manager's dial succeeds, so a slow
	// or unreachable host never delays plugin startup, and can never block
	// requests for any other host either. See YamcsHost.runConnectionManager.
	multiplexer.StartConnectionManagers()

	router := mux.NewRouter()
	datasource.registerRoutes(router)
	datasource.CallResourceHandler = httpadapter.New(router)

	return &datasource, nil

}

// SubscribeStream handles the initial data request when a user subscribes to a stream.
// It fetches the historical data based on the query and returns it as the initial response.
func (d *Datasource) SubscribeStream(ctx context.Context, req *backend.SubscribeStreamRequest) (*backend.SubscribeStreamResponse, error) {

	var q PluginQuery

	// Parse the query from the request payload
	if err := json.Unmarshal(req.Data, &q); err != nil {
		return nil, err
	}
	if err := q.Validate(); err != nil {
		return nil, err
	}

	// Retrieve the endpoint associated with the requested stream
	endpoint, err := d.multiplexer.GetEndpoint(q.EndpointID)
	if err != nil {
		return nil, err
	}

	// Demands/Subscriptions just ack immediately below without touching the
	// endpoint's host/instance state at all, so they're exempt from the
	// readiness check (and, for Demands specifically, are meant to work even
	// while the host is disconnected - see RunDemandsStream).
	if q.Type != Demands && q.Type != Subscriptions {
		// Fail fast, purely from in-memory state, if this endpoint's host isn't
		// connected or its instance/processor hasn't resolved. This never touches
		// the network: if the host isn't connected, it asks the host's background
		// connection manager to try (a non-blocking request, not a dial performed
		// here) and returns immediately. Grafana Live retries failed stream
		// subscriptions on its own schedule for as long as the panel stays open,
		// so returning fast here (instead of attempting - and failing - a real
		// historical-data request against a host/instance known to be
		// unavailable) is what keeps a persistently broken query from flooding
		// Yamcs with doomed requests, no matter how many panels/users retry it.
		if err := endpoint.EnsureReady(); err != nil {
			return nil, err
		}
	}

	// Create a Grafana data frame based on the requested query type
	var frame *data.Frame
	switch q.Type {
	case Graph, SingleValue, DiscreteValue:
		if len(q.Parameters) > 1 {
			// Must match RunMultiParameterStream's frame schema exactly - see
			// DatasourceMultiParameterGraphFrame's doc comment for why.
			frame, err = DatasourceMultiParameterGraphFrame(ctx, endpoint, q)
		} else if q.Type == Graph {
			frame, err = DatasourceGraphFrame(ctx, endpoint, q)
		} else if q.Type == SingleValue {
			frame, err = DatasourceSingleValueFrame(ctx, endpoint, q)
		} else {
			frame, err = DatasourceDiscreteValueFrame(ctx, endpoint, q)
		}
	case Image:
		frame, err = DatasourceSingleValueFrame(ctx, endpoint, q)
	case Events:
		frame, err = DatasourceEventsFrame(ctx, endpoint, q)
	case Commanding:
		frame, err = DatasourceCommandFrame(ctx, endpoint, q)
	case CommandHistory:
		frame, err = DatasourceCommandHistoryFrame(ctx, endpoint, q)
	case Alarms:
		frame, err = DatasourceAlarmsFrame(ctx, endpoint, q)
	case Links:
		frame, err = DatasourceLinksFrame(ctx, endpoint, q)
	case Demands, Subscriptions:
		return &backend.SubscribeStreamResponse{
			Status: backend.SubscribeStreamStatusOK,
		}, nil
	case Time:
		frame, err = DatasourceTimeFrame(ctx, endpoint, q)
	default:
		return nil, exception.New("query type not identified", "QUERY_TYPE_NOT_FOUND")
	}

	if err != nil {
		return nil, err
	}
	setPreferredVisualization(frame, q.Type)

	// Convert the data frame into an initial response format for Grafana
	initialData, err := backend.NewInitialFrame(frame, data.IncludeAll)
	if err != nil {
		return nil, err
	}

	return &backend.SubscribeStreamResponse{
		Status:      backend.SubscribeStreamStatusOK,
		InitialData: initialData,
	}, nil
}

// PublishStream is required by the plugin SDK but is not currently used.
// It simply returns an OK status.
func (d *Datasource) PublishStream(context.Context, *backend.PublishStreamRequest) (*backend.PublishStreamResponse, error) {
	return &backend.PublishStreamResponse{
		Status: backend.PublishStreamStatusOK,
	}, nil
}

// RunStream continuously streams real-time data to users viewing the stream.
//
// Unlike a shared stream, this stream is user-specific because the data depends on
// user-configurable parameters such as time interval and number of data points.
//
// Graph stream frequency is determined by `timeInterval / maxDataPoints`, with
// a minimum interval of 200ms.
//
// If the parameter stream buffer has accumulated too much data, rather than sending
// every single data point, it calculates an average (for numeric values) or the most
// frequent value (for non-numeric values). This behavior ensures consistency with
// how historical data is retrieved, making real-time and historical views seamless.
func (d *Datasource) RunStream(ctx context.Context, req *backend.RunStreamRequest, sender *backend.StreamSender) error {

	var q PluginQuery

	// Parse the query from the request payload
	if err := json.Unmarshal(req.Data, &q); err != nil {
		return err
	}
	if err := q.Validate(); err != nil {
		return err
	}

	// Retrieve the endpoint associated with the requested stream
	endpoint, err := d.multiplexer.GetEndpoint(q.EndpointID)
	if err != nil {
		return err
	}

	// Same fast, in-memory-only readiness check as SubscribeStream: if the
	// host isn't connected yet, request a (background, non-blocking) connect
	// attempt and return immediately rather than blocking this call on a
	// dial. Grafana Live's RunStream retry/backoff will call us again later.
	//
	// Demands is exempt: RunDemandsStream only reports local in-memory
	// endpoint diagnostic state and is intentionally designed to keep running
	// across host disconnects/reconnects.
	if q.Type != Demands {
		if err := endpoint.EnsureReady(); err != nil {
			return err
		}
	}

	// Route the stream to the appropriate handler. RunParameterStream itself
	// handles both one parameter and several - see its doc comment.
	switch q.Type {
	case Graph, SingleValue, DiscreteValue, Image:
		return RunParameterStream(ctx, req, sender, endpoint, q)
	case Events:
		return RunEventStream(ctx, req, sender, endpoint, q)
	case Demands:
		return RunDemandsStream(ctx, req, sender, endpoint, q)
	case Subscriptions:
		return RunSubscriptionStream(ctx, req, sender, endpoint, q)
	case CommandHistory:
		return RunCommandHistoryStream(ctx, req, sender, endpoint, q)
	case Alarms:
		return RunAlarmsStream(ctx, req, sender, endpoint, q)
	case Links:
		return RunLinksStream(ctx, req, sender, endpoint, q)
	case Time:
		return RunTimeStream(ctx, req, sender, endpoint, q)
	default:
		return exception.New("query type not identified", "QUERY_TYPE_NOT_FOUND")
	}
}

// Dispose here tells plugin SDK that plugin wants to clean up resources when a new instance is created.
func (d *Datasource) Dispose() {
	d.multiplexer.Dispose()
}
