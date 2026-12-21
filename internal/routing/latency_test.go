// Copyright The E2BGateway Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package routing

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/sessionstore"
)

func TestBackendLatencies(t *testing.T) {
	var scores backendLatencies
	now := time.Now()
	candidates := []string{"fast", "slow"}
	scores.observe("fast", 10*time.Millisecond, now)
	require.Empty(t, scores.fastest(candidates, now), "one missing sample requires warmup")
	scores.observe("slow", 30*time.Millisecond, now)
	scores.observe("fast", 60*time.Millisecond, now)
	require.Equal(t, 20*time.Millisecond, scores.samples["fast"].ewma)
	require.Equal(t, []string{"fast"}, scores.fastest(candidates, now))

	stale := now.Add(time.Minute)
	require.Empty(t, scores.fastest(candidates, stale))
	scores.observe("fast", 30*time.Millisecond, stale)
	scores.observe("slow", 30*time.Millisecond, stale)
	require.Equal(t, candidates, scores.fastest(candidates, stale), "expired samples must not bias new scores")
}

func TestLatencyRoutingWithoutWeightedRules(t *testing.T) {
	reg := latencyTestRegistry(t)
	r := NewRouter(config.RoutingConfig{Strategy: "latency-based"}, reg)
	t.Cleanup(r.Stop)
	selectName := func() string {
		name, err := r.SelectBackendForCreate(t.Context(), &RoutingRequest{})
		require.NoError(t, err)
		return name
	}
	require.ElementsMatch(t, []string{"east", "west", "spare"}, []string{selectName(), selectName(), selectName()})
	r.ObserveCreateLatency("east", time.Millisecond)
	r.ObserveCreateLatency("west", 20*time.Millisecond)
	r.ObserveCreateLatency("spare", 30*time.Millisecond)
	require.Equal(t, "east", selectName())
}

func TestLatencyRoutingWithRulesAndFailover(t *testing.T) {
	r := NewRouter(config.RoutingConfig{
		Strategy: "latency-based",
		Strategies: []config.RoutingStrategy{
			{Name: "tenant-static", Rules: []config.RoutingRule{{Tenant: "acme", Backend: "west"}}},
			{Name: "template-routing", Rules: []config.RoutingRule{{Template: "special", Backend: "west"}}},
			{Name: "weighted", Rules: []config.RoutingRule{{Backend: "east"}, {Backend: "west"}, {Backend: "missing"}}},
		},
		Failover: config.FailoverConfig{Enabled: true, Chain: []string{"spare", "west"}},
	}, latencyTestRegistry(t))
	t.Cleanup(r.Stop)
	r.ObserveCreateLatency("east", 20*time.Millisecond)
	r.ObserveCreateLatency("west", 40*time.Millisecond)
	r.ObserveCreateLatency("spare", time.Millisecond)
	selectName := func(req RoutingRequest) string {
		name, err := r.SelectBackendForCreate(t.Context(), &req)
		require.NoError(t, err)
		return name
	}

	require.Equal(t, "east", selectName(RoutingRequest{}), "use only configured candidates")
	require.Equal(t, "west", selectName(RoutingRequest{TemplateID: "special"}))
	require.Equal(t, "west", selectName(RoutingRequest{TenantID: "acme"}))
	r.healthStatus["east"].healthy = false // No health loop is running in this test.
	require.Equal(t, "west", selectName(RoutingRequest{}), "skip faster unhealthy backend")
	r.healthStatus["west"].healthy = false
	require.Equal(t, "spare", selectName(RoutingRequest{}), "no healthy candidates: honor failover chain")
	require.Equal(t, "spare", selectName(RoutingRequest{TemplateID: "special"}), "unhealthy explicit route keeps failover semantics")
}

func TestLatencyRoutingConcurrent(t *testing.T) {
	r := NewRouter(config.RoutingConfig{Strategy: "latency-based"}, latencyTestRegistry(t))
	t.Cleanup(r.Stop)
	r.ObserveCreateLatency("east", time.Millisecond)
	r.ObserveCreateLatency("west", 2*time.Millisecond)
	r.ObserveCreateLatency("spare", 3*time.Millisecond)
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 100 {
				r.ObserveCreateLatency("east", time.Millisecond)
				name, err := r.SelectBackendForCreate(t.Context(), &RoutingRequest{})
				if err != nil || name != "east" {
					t.Errorf("SelectBackendForCreate = %q, %v; want east", name, err)
					return
				}
			}
		})
	}
	workers.Wait()
}

func TestLatencyRoutingDoesNotAffectNonCreateSelection(t *testing.T) {
	tests := []struct {
		name     string
		failover config.FailoverConfig
		want     string
	}{
		{name: "default", want: "west"},
		{name: "failover chain", failover: config.FailoverConfig{Enabled: true, Chain: []string{"spare", "west"}}, want: "spare"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRouter(config.RoutingConfig{
				Strategy:       "latency-based",
				DefaultBackend: "west",
				Failover:       tt.failover,
			}, latencyTestRegistry(t))
			t.Cleanup(r.Stop)
			checkFallback := func() {
				name, err := r.SelectBackend(t.Context(), &RoutingRequest{})
				require.NoError(t, err)
				require.Equal(t, tt.want, name)
			}

			checkFallback() // No scores: do not use the creation warmup rotation.
			r.ObserveCreateLatency("east", time.Millisecond)
			r.ObserveCreateLatency("west", 20*time.Millisecond)
			r.ObserveCreateLatency("spare", 30*time.Millisecond)
			checkFallback() // Fresh scores must not replace the legacy fallback.
		})
	}
}

func latencyTestRegistry(t *testing.T) *adapter.Registry {
	t.Helper()
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	for _, name := range []string{"east", "west", "spare"} {
		require.NoError(t, reg.Register(&stubAdapter{name: name, healthy: true}))
	}
	return reg
}
