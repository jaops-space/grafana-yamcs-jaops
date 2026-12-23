package config

import (
	"strings"
	"testing"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
)

func TestExtractConfigRejectsMalformedJSONAndNullEntries(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		wantErr string
	}{
		{
			name:    "malformed JSON is rejected before processing entries",
			json:    `{"hosts":{"h1":null}} trailing`,
			wantErr: "could not unmarshal PluginSettings json",
		},
		{
			name:    "null host",
			json:    `{"hosts":{"h1":null}}`,
			wantErr: `host "h1" is null`,
		},
		{
			name:    "null endpoint",
			json:    `{"endpoints":{"e1":null}}`,
			wantErr: `endpoint "e1" is null`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := backend.DataSourceInstanceSettings{JSONData: []byte(tt.json)}
			_, _, err := ExtractConfig(source)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
			}
		})
	}
}

func TestInvalidHostAddressIsNotIncludedInDisplayNameOrValidationError(t *testing.T) {
	const address = "user:secret@example.com:8090"
	host := &YamcsHostConfiguration{Path: address}

	if got := host.DisplayName(); got != "host at <invalid address>" {
		t.Fatalf("unexpected display name: %q", got)
	}
	err := host.Validate(&YamcsPluginConfiguration{})
	if err == nil {
		t.Fatal("expected invalid host address error")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("validation error exposed host credentials: %q", err)
	}
}

func TestHostAliases(t *testing.T) {
	h := &YamcsHostConfiguration{Path: "localhost:8090", Aliases: map[string]string{"fm1": "sat-1", "fm2": "bad/id"}}
	if got := h.EndpointID("fm1"); got != "sat-1" {
		t.Errorf("alias: %s", got)
	}
	if got := h.EndpointID("fm2"); got != "fm2" {
		t.Errorf("invalid alias used: %s", got)
	}
	if got := h.EndpointID("other"); got != "other" {
		t.Errorf("no alias: %s", got)
	}

	if err := h.Validate(nil); err == nil || !strings.Contains(err.Error(), `"bad/id"`) {
		t.Errorf("invalid alias not reported: %v", err)
	}

	h.Aliases = map[string]string{"fm1": "sat", "fm2": "sat"}
	if err := h.Validate(nil); err == nil || !strings.Contains(err.Error(), "fm1 and fm2") {
		t.Errorf("duplicate alias not reported: %v", err)
	}

	h.Aliases = map[string]string{"fm1": "sat-1.a_b", "fm2": "sat-2"}
	if err := h.Validate(nil); err != nil {
		t.Errorf("valid aliases rejected: %v", err)
	}
}
