package source

import (
	"sync"
	"testing"
	"time"

	"github.com/jaops-space/grafana-yamcs-jaops/api/yamcs/protobuf/instances"
	"github.com/jaops-space/grafana-yamcs-jaops/pkg/config"
	"github.com/jaops-space/grafana-yamcs-jaops/pkg/yamcs/client"
)

func discoveringHost(id string, aliases map[string]string, names ...string) *YamcsHost {
	h := &YamcsHost{
		Instances:     map[string]*YamcsHostInstance{},
		Configuration: &config.YamcsHostConfiguration{ID: id, Path: id + ":8090", DiscoverInstances: true, Aliases: aliases},
	}
	running := instances.YamcsInstance_RUNNING
	for _, n := range names {
		name := n
		h.Instances[n] = &YamcsHostInstance{
			Instance:   &instances.YamcsInstance{Name: &name, State: &running, Labels: map[string]string{"mdb": "pussim"}},
			Processors: map[string]client.Processor{},
		}
	}
	return h
}

func TestDiscoverEndpoints(t *testing.T) {
	mux := &Multiplexer{Hosts: map[string]*YamcsHost{}, Endpoints: map[string]*YamcsEndpoint{}}
	a := discoveringHost("yamcs-a", map[string]string{"fm1": "sat-9"}, "sat-1", "fm1")
	mux.Hosts["yamcs-a"] = a
	// A configured endpoint with a discovered instance's ID wins.
	mux.Endpoints["sat-1"] = mux.newEndpoint("sat-1", &config.YamcsEndpointConfiguration{Host: "yamcs-a", Instance: "sat-1", Processor: "replay"}, a)

	made := mux.discoverEndpoints("yamcs-a", a, nil)
	if len(made) != 1 || made[0].ID != "sat-9" {
		t.Fatalf("made %v", made)
	}
	ep := mux.Endpoints["sat-9"]
	if !ep.Discovered || ep.Configuration.Instance != "fm1" || ep.Configuration.Host != "yamcs-a" || ep.Labels()["mdb"] != "pussim" {
		t.Errorf("endpoint %+v", ep.Configuration)
	}
	if mux.Endpoints["sat-1"].Discovered || mux.Endpoints["sat-1"].Configuration.Processor != "replay" {
		t.Errorf("configured endpoint replaced")
	}
	if again := mux.discoverEndpoints("yamcs-a", a, nil); len(again) != 0 {
		t.Errorf("discovered again: %v", again)
	}

	// fm1 moves to yamcs-b: a is not connected (its listing no longer counts),
	// so the endpoint follows.
	b := discoveringHost("yamcs-b", map[string]string{"fm1": "sat-9"}, "fm1")
	mux.Hosts["yamcs-b"] = b
	made = mux.discoverEndpoints("yamcs-b", b, nil)
	if len(made) != 1 || mux.Endpoints["sat-9"].GetHost() != b {
		t.Errorf("not moved: %v", made)
	}

	// A host without discovery makes nothing.
	c := discoveringHost("yamcs-c", nil, "sat-3")
	c.Configuration.DiscoverInstances = false
	if made := mux.discoverEndpoints("yamcs-c", c, nil); len(made) != 0 {
		t.Errorf("made %v", made)
	}
}

func TestDiscoverSkipsStopped(t *testing.T) {
	mux := &Multiplexer{Hosts: map[string]*YamcsHost{}, Endpoints: map[string]*YamcsEndpoint{}}
	a := discoveringHost("yamcs-a", nil, "sat-1")
	offline := instances.YamcsInstance_OFFLINE
	a.Instances["sat-1"].Instance.State = &offline
	if made := mux.discoverEndpoints("yamcs-a", a, nil); len(made) != 0 {
		t.Errorf("made %v", made)
	}
}

func setState(h *YamcsHost, name string, state instances.YamcsInstance_InstanceState) {
	s := state
	h.Instances[name].Instance.State = &s
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestDiscoverMoveRetiresOldEndpoint(t *testing.T) {
	mux := &Multiplexer{Hosts: map[string]*YamcsHost{}, Endpoints: map[string]*YamcsEndpoint{}}
	a := discoveringHost("yamcs-a", nil, "sat-1")
	mux.discoverEndpoints("yamcs-a", a, nil)
	old := mux.Endpoints["sat-1"]

	b := discoveringHost("yamcs-b", nil, "sat-1")
	mux.discoverEndpoints("yamcs-b", b, nil)
	if cur := mux.Endpoints["sat-1"]; cur == old || cur.GetHost() != b {
		t.Fatalf("not moved")
	}
	if !isClosed(old.Retired()) {
		t.Errorf("old endpoint not retired: its streams would stay on the old host")
	}
	if _, err := old.GetClient(); err == nil {
		t.Errorf("retired endpoint still hands out a client")
	}
	if err := old.EnsureReady(); err == nil {
		t.Errorf("retired endpoint reported ready")
	}
	if mux.Endpoints["sat-1"].IsRetired() {
		t.Errorf("new endpoint retired")
	}
}

func TestDiscoverRestartReplacesEndpoint(t *testing.T) {
	mux := &Multiplexer{Hosts: map[string]*YamcsHost{}, Endpoints: map[string]*YamcsEndpoint{}}
	a := discoveringHost("yamcs-a", nil, "sat-1")
	mux.discoverEndpoints("yamcs-a", a, nil)
	first := mux.Endpoints["sat-1"]

	// Still running at the next listing: nothing changes.
	if made := mux.discoverEndpoints("yamcs-a", a, a.runningInstances()); len(made) != 0 || mux.Endpoints["sat-1"] != first {
		t.Fatalf("running instance replaced: %v", made)
	}

	// Stops: the endpoint keeps its ID but its streams end.
	was := a.runningInstances()
	setState(a, "sat-1", instances.YamcsInstance_OFFLINE)
	if made := mux.discoverEndpoints("yamcs-a", a, was); len(made) != 0 {
		t.Fatalf("stopped instance connected: %v", made)
	}
	stopped := mux.Endpoints["sat-1"]
	if stopped == nil || stopped == first || !first.IsRetired() || stopped.IsRetired() {
		t.Fatalf("stopped instance's endpoint not replaced")
	}
	if stopped.InstanceRunning() {
		t.Errorf("stopped instance reported running")
	}
	// Stays stopped: left alone.
	if mux.discoverEndpoints("yamcs-a", a, a.runningInstances()); mux.Endpoints["sat-1"] != stopped {
		t.Errorf("stopped endpoint replaced again")
	}

	// Starts again: a fresh endpoint is made, to be connected (re-subscribed).
	was = a.runningInstances()
	setState(a, "sat-1", instances.YamcsInstance_RUNNING)
	made := mux.discoverEndpoints("yamcs-a", a, was)
	if len(made) != 1 || made[0].Endpoint != mux.Endpoints["sat-1"] || made[0].Endpoint == stopped {
		t.Fatalf("restarted instance not re-subscribed: %v", made)
	}
	if !stopped.IsRetired() {
		t.Errorf("endpoint of the stopped instance not retired")
	}
}

func TestDiscoverRemovesGoneInstance(t *testing.T) {
	mux := &Multiplexer{Hosts: map[string]*YamcsHost{}, Endpoints: map[string]*YamcsEndpoint{}}
	a := discoveringHost("yamcs-a", nil, "sat-1", "sat-2")
	a.Configuration.ID = "yamcs-a"
	mux.Endpoints["manual"] = mux.newEndpoint("manual", &config.YamcsEndpointConfiguration{Host: "yamcs-a", Instance: "sat-2"}, a)
	mux.discoverEndpoints("yamcs-a", a, nil)
	gone := mux.Endpoints["sat-1"]

	was := a.runningInstances()
	delete(a.Instances, "sat-1")
	delete(a.Instances, "sat-2")
	mux.discoverEndpoints("yamcs-a", a, was)
	if _, ok := mux.Endpoints["sat-1"]; ok {
		t.Errorf("endpoint of a deleted instance kept")
	}
	if !gone.IsRetired() {
		t.Errorf("endpoint of a deleted instance not retired")
	}
	if _, ok := mux.Endpoints["manual"]; !ok {
		t.Errorf("configured endpoint removed")
	}
}

func TestDiscoverCollisionsKeepTheFirst(t *testing.T) {
	mux := &Multiplexer{Hosts: map[string]*YamcsHost{}, Endpoints: map[string]*YamcsEndpoint{}}
	// Two instances aliased to one ID: the first (by name) keeps it.
	a := discoveringHost("yamcs-a", map[string]string{"fm1": "sat", "fm2": "sat"}, "fm1", "fm2")
	made := mux.discoverEndpoints("yamcs-a", a, nil)
	if len(made) != 1 || mux.Endpoints["sat"].Configuration.Instance != "fm1" {
		t.Fatalf("made %v", made)
	}
	if len(mux.collisions) != 1 {
		t.Errorf("collisions %v", mux.collisions)
	}
	// Logged once: the next listing neither changes nor forgets it.
	if made := mux.discoverEndpoints("yamcs-a", a, a.runningInstances()); len(made) != 0 || len(mux.collisions) != 1 {
		t.Errorf("made %v, collisions %v", made, mux.collisions)
	}
}

func TestDisposeStopsDiscovery(t *testing.T) {
	saved := discoveryInterval
	discoveryInterval = time.Millisecond
	defer func() { discoveryInterval = saved }()

	mux := &Multiplexer{Hosts: map[string]*YamcsHost{}, Endpoints: map[string]*YamcsEndpoint{}}
	a := discoveringHost("yamcs-a", nil, "sat-1")
	mux.Hosts["yamcs-a"] = a
	mux.discoverEndpoints("yamcs-a", a, nil)
	ep := mux.Endpoints["sat-1"]

	done := make(chan struct{})
	go func() {
		mux.runDiscovery("yamcs-a", a)
		close(done)
	}()
	time.Sleep(5 * time.Millisecond)
	mux.Dispose()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("discovery loop outlived Dispose")
	}
	if !ep.IsRetired() {
		t.Errorf("Dispose left an endpoint's streams running")
	}
	// A listing that finishes after Dispose adds nothing.
	if made := mux.discoverEndpoints("yamcs-a", a, nil); len(made) != 0 || len(mux.Endpoints) != 0 {
		t.Errorf("discovered after Dispose: %v", made)
	}
}

func TestDisposeRacesDiscovery(t *testing.T) {
	// Run with -race: Dispose and a listing touch the endpoint map together.
	mux := &Multiplexer{Hosts: map[string]*YamcsHost{}, Endpoints: map[string]*YamcsEndpoint{}}
	a := discoveringHost("yamcs-a", nil, "sat-1", "sat-2")
	mux.Hosts["yamcs-a"] = a
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			mux.discoverEndpoints("yamcs-a", a, nil)
			mux.ListEndpoints()
		}
	}()
	go func() {
		defer wg.Done()
		mux.Dispose()
	}()
	wg.Wait()
}
