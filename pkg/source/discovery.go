package source

import (
	"context"
	"sort"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/jaops-space/grafana-yamcs-jaops/api/yamcs/protobuf/instances"
	"github.com/jaops-space/grafana-yamcs-jaops/pkg/config"
)

// discoveryInterval is how often a host with DiscoverInstances lists its
// instances again while connected (new instances, instances moved to it from
// another host of the datasource).
var discoveryInterval = 30 * time.Second

// hasRunningInstance reports whether the host is connected and runs the
// instance, as of its last listing.
func (host *YamcsHost) hasRunningInstance(name string) bool {
	if !host.IsConnected() {
		return false
	}
	host.mu.RLock()
	defer host.mu.RUnlock()
	hi, ok := host.Instances[name]
	return ok && hi.Instance.GetState() == instances.YamcsInstance_RUNNING
}

// runningInstances returns the names of the host's running instances, as of
// its last listing.
func (host *YamcsHost) runningInstances() map[string]bool {
	host.mu.RLock()
	defer host.mu.RUnlock()
	running := make(map[string]bool, len(host.Instances))
	for name, hi := range host.Instances {
		if hi.Instance.GetState() == instances.YamcsInstance_RUNNING {
			running[name] = true
		}
	}
	return running
}

// staleSubscriptions names an instance whose subscriptions on a host belong
// to an endpoint that has been retired.
type staleSubscriptions struct {
	host     *YamcsHost
	instance string
}

// discoverEndpoints keeps the endpoints of a host with DiscoverInstances in
// line with its last listing, and returns the endpoints it made, not yet
// connected:
//   - each running instance without an endpoint gets one; its ID is the
//     instance's name or its alias, on the default (realtime) processor;
//   - a discovered endpoint whose instance is gone from its old host
//     (connected, but no longer running it) and runs on this one moves here;
//   - wasRunning is the host's running instances as of the listing before
//     (nil if unknown): a discovered endpoint whose instance started or
//     stopped since is replaced, so its streams start over;
//   - a discovered endpoint whose instance this host no longer lists is
//     removed.
//
// An endpoint that is replaced or removed is retired, which ends its streams,
// and its instance's subscriptions on its host are halted. Endpoints
// configured by hand are never replaced. Called after resolveHostInstances.
func (mux *Multiplexer) discoverEndpoints(hostID string, host *YamcsHost, wasRunning map[string]bool) []hostEndpoint {
	if host.Configuration == nil || !host.Configuration.DiscoverInstances {
		return nil
	}
	host.mu.RLock()
	listed := make(map[string]bool, len(host.Instances))
	var names []string
	for name, hi := range host.Instances {
		listed[name] = true
		if hi.Instance.GetState() == instances.YamcsInstance_RUNNING {
			names = append(names, name)
		}
	}
	host.mu.RUnlock()
	sort.Strings(names)
	running := make(map[string]bool, len(names))
	for _, name := range names {
		running[name] = true
	}

	var made []hostEndpoint
	var stale []staleSubscriptions
	retire := func(ep *YamcsEndpoint) {
		ep.retire()
		if h := ep.GetHost(); h != nil {
			stale = append(stale, staleSubscriptions{host: h, instance: ep.Configuration.Instance})
		}
	}

	mux.SyncMux.Lock()
	if mux.lifetime().Err() != nil {
		// Disposed: the maps are being torn down.
		mux.SyncMux.Unlock()
		return nil
	}
	for _, name := range names {
		id := host.Configuration.EndpointID(name)
		if old, ok := mux.Endpoints[id]; ok {
			switch {
			case !old.Discovered:
				mux.warnCollision(id, host, name, "Discovered instance has the ID of a configured endpoint, keeping the configured one")
				continue
			case old.GetHost() == host && old.Configuration.Instance != name:
				mux.warnCollision(id, host, name, "Two instances of a host map to the same endpoint ID, keeping the first", "other", old.Configuration.Instance)
				continue
			case old.GetHost() == host:
				if wasRunning == nil || wasRunning[name] {
					mux.resolveCollision(id, host, name)
					continue
				}
				backend.Logger.Info("Discovered instance restarted, replacing its endpoint", "endpoint", id, "host", host.Name())
			default:
				if oldHost := old.GetHost(); oldHost != nil && oldHost.hasRunningInstance(old.Configuration.Instance) {
					mux.warnCollision(id, host, name, "Instance discovered on two hosts, keeping the first", "other", oldHost.Name())
					continue
				}
				backend.Logger.Info("Discovered endpoint moved", "endpoint", id, "host", host.Name())
			}
			retire(old)
		}
		mux.resolveCollision(id, host, name)
		ep := mux.newDiscoveredEndpoint(id, hostID, name, host)
		mux.Endpoints[id] = ep
		made = append(made, hostEndpoint{ID: id, Endpoint: ep})
	}
	for id, ep := range mux.Endpoints {
		if !ep.Discovered || ep.GetHost() != host || ep.IsRetired() {
			continue
		}
		name := ep.Configuration.Instance
		switch {
		case !listed[name]:
			backend.Logger.Info("Discovered instance is gone, removing its endpoint", "endpoint", id, "host", host.Name())
			retire(ep)
			delete(mux.Endpoints, id)
		case !running[name] && (wasRunning == nil || wasRunning[name]):
			// Stopped: keep the ID (shown offline) but end its streams.
			backend.Logger.Info("Discovered instance stopped, replacing its endpoint", "endpoint", id, "host", host.Name())
			retire(ep)
			mux.Endpoints[id] = mux.newDiscoveredEndpoint(id, hostID, name, host)
		}
	}
	mux.SyncMux.Unlock()

	// Outside the lock: halting sends a cancel per subscription. Done before
	// the caller connects the new endpoints, which subscribe afresh.
	for _, s := range stale {
		if cli := s.host.GetClient(); cli != nil {
			cli.HaltSubscriptionsForInstance(s.instance)
		}
	}
	return made
}

func (mux *Multiplexer) newDiscoveredEndpoint(id, hostID, instance string, host *YamcsHost) *YamcsEndpoint {
	cfg := &config.YamcsEndpointConfiguration{ID: id, Name: id, Host: hostID, Instance: instance}
	ep := mux.newEndpoint(id, cfg, host)
	ep.Discovered = true
	return ep
}

// warnCollision logs, once rather than at every listing, that a host's
// instance did not get endpoint ID id because something else has it;
// resolveCollision forgets it once the instance gets the ID. Called with
// SyncMux held.
func (mux *Multiplexer) warnCollision(id string, host *YamcsHost, instance, msg string, args ...any) {
	key := collisionKey(id, host, instance)
	if mux.collisions[key] {
		return
	}
	if mux.collisions == nil {
		mux.collisions = map[string]bool{}
	}
	mux.collisions[key] = true
	backend.Logger.Warn(msg, append([]any{"endpoint", id, "host", host.Name(), "instance", instance}, args...)...)
}

func (mux *Multiplexer) resolveCollision(id string, host *YamcsHost, instance string) {
	delete(mux.collisions, collisionKey(id, host, instance))
}

func collisionKey(id string, host *YamcsHost, instance string) string {
	return id + "|" + host.Name() + "|" + instance
}

// runDiscovery lists a discovering host's instances every discoveryInterval
// while it is connected and sets up the endpoints it finds, until the host's
// connection manager stops or the Multiplexer is disposed.
func (mux *Multiplexer) runDiscovery(hostID string, host *YamcsHost) {
	ticker := time.NewTicker(discoveryInterval)
	defer ticker.Stop()
	done := mux.lifetime().Done()
	for {
		select {
		case <-host.stopManager:
			return
		case <-done:
			return
		case <-ticker.C:
		}
		if !host.IsConnected() {
			continue
		}
		mux.refreshHost(hostID, host)
	}
}

func (mux *Multiplexer) refreshHost(hostID string, host *YamcsHost) {
	host.connectMu.Lock()
	defer host.connectMu.Unlock()
	cli := host.GetClient()
	if cli == nil {
		return
	}
	// Under the Multiplexer's lifetime, so Dispose cancels a listing in flight.
	ctx, cancel := context.WithTimeout(mux.lifetime(), 20*time.Second)
	defer cancel()
	wasRunning := host.runningInstances()
	if err := resolveHostInstances(ctx, host, cli); err != nil {
		if ctx.Err() == nil {
			backend.Logger.Warn("Could not list instances", "host", host.Name(), "error", err)
		}
		return
	}
	errs := map[string]error{}
	for _, e := range mux.discoverEndpoints(hostID, host, wasRunning) {
		mux.connectEndpoint(ctx, e.ID, e.Endpoint, host, cli, true, errs)
	}
	for id, err := range errs {
		backend.Logger.Warn("Could not set up discovered endpoint", "endpoint", id, "host", host.Name(), "error", err)
	}
}

// InstanceRunning reports whether the endpoint's host is connected and runs
// its instance, as of the host's last listing.
func (ep *YamcsEndpoint) InstanceRunning() bool {
	host := ep.GetHost()
	return host != nil && ep.Configuration != nil && host.hasRunningInstance(ep.Configuration.Instance)
}

// Labels returns the labels of the endpoint's Yamcs instance (e.g. Oasis's
// mdb, mdbVersion, config), as of the host's last listing.
func (ep *YamcsEndpoint) Labels() map[string]string {
	host := ep.GetHost()
	if host == nil || ep.Configuration == nil {
		return nil
	}
	host.mu.RLock()
	defer host.mu.RUnlock()
	hi, ok := host.Instances[ep.Configuration.Instance]
	if !ok {
		return nil
	}
	return hi.Instance.GetLabels()
}

// ListEndpoints returns the endpoints by ID: configured and discovered.
func (mux *Multiplexer) ListEndpoints() map[string]*YamcsEndpoint {
	mux.SyncMux.RLock()
	defer mux.SyncMux.RUnlock()
	out := make(map[string]*YamcsEndpoint, len(mux.Endpoints))
	for id, ep := range mux.Endpoints {
		out[id] = ep
	}
	return out
}

// Discovers reports whether a host of the configuration discovers instances.
func Discovers(cfg *config.YamcsPluginConfiguration) bool {
	for _, h := range cfg.Hosts {
		if h != nil && h.DiscoverInstances {
			return true
		}
	}
	return false
}
