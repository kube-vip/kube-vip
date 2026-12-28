package cluster

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/vip"
)

func TestARPHealthCheckLoop_RelinquishesAfterThreshold(t *testing.T) {
	t.Parallel()

	statuses := []int{
		http.StatusServiceUnavailable,
		http.StatusOK,
		http.StatusServiceUnavailable,
		http.StatusServiceUnavailable,
	}

	var checks atomic.Int32
	handler := func(w http.ResponseWriter, _ *http.Request) {
		i := int(checks.Add(1)) - 1
		if i >= len(statuses) {
			i = len(statuses) - 1
		}
		w.WriteHeader(statuses[i])
	}
	healthcheck := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(healthcheck.Close)

	cfg := newARPHealthCheckConfig(healthcheck.URL)
	cfg.ControlPlaneHealthCheck.FailureThreshold = 2
	c, err := InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relinquished := make(chan struct{})
	timing := healthCheckTiming(cfg, cfg.ControlPlaneHealthCheck.FailureThreshold)
	callbacks := newARPHealthCheckCallbacks(t, func() { close(relinquished) }, func() {})
	go c.healthCheckLoop(ctx, cfg, callbacks, timing)

	select {
	case <-relinquished:
		if got := int(checks.Load()); got != len(statuses) {
			t.Fatalf("health checks before relinquishing = %d, want %d", got, len(statuses))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("leadership was not relinquished after health check failures")
	}
}

func TestARPHealthCheckLoop_StopsOnContextCancel(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	handler := func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}
	healthcheck := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(healthcheck.Close)

	cfg := newARPHealthCheckConfig(healthcheck.URL)
	c, err := InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relinquished := make(chan struct{}, 1)
	callbacks := newARPHealthCheckCallbacks(t, func() { relinquished <- struct{}{} }, func() {})
	done := make(chan struct{})
	go func() {
		timing := healthCheckTiming(cfg, cfg.ControlPlaneHealthCheck.FailureThreshold)
		c.healthCheckLoop(ctx, cfg, callbacks, timing)
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("health check did not start")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("health check did not stop after context cancellation")
	}

	select {
	case <-relinquished:
		t.Fatal("health check relinquished leadership after context cancellation")
	default:
	}
}

func TestARPHealthCheckLoop_DoesNotRelinquishWhenCancelledAtThreshold(t *testing.T) {
	t.Parallel()

	healthcheck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(healthcheck.Close)

	cfg := newARPHealthCheckConfig(healthcheck.URL)
	c, err := InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var failures atomic.Int32
	callbacks := &healthCheckCallbacks{
		onHealthy: func() {},
		// The threshold is reached in the same tick that shutdown cancels the context.
		onUnhealthy: func(thresholdReached bool) bool {
			if thresholdReached {
				cancel()
			}
			return thresholdReached
		},
		onExit:    func(context.Context) {},
		onFailure: func() { failures.Add(1) },
	}

	done := make(chan struct{})
	go func() {
		timing := healthCheckTiming(cfg, cfg.ControlPlaneHealthCheck.FailureThreshold)
		c.healthCheckLoop(ctx, cfg, callbacks, timing)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("health check loop did not stop")
	}
	if n := failures.Load(); n != 0 {
		t.Fatalf("onFailure called %d time(s) after the context was cancelled, want 0", n)
	}
}

func newARPHealthCheckConfig(url string) *kubevip.Config {
	return &kubevip.Config{
		EnableARP:          true,
		EnableControlPlane: true,
		ControlPlaneHealthCheck: kubevip.HealthCheck{
			Address:          url,
			PeriodSeconds:    1,
			TimeoutSeconds:   2,
			FailureThreshold: 1,
		},
	}
}

type bgpCall struct {
	ctx context.Context
	// ctxErr is ctx.Err() at call time; the caller may cancel ctx after the call returns.
	ctxErr       error
	addr, object string
}

type fakeBGP struct {
	order              *[]string
	addErr, delErr     error
	addCalls, delCalls []bgpCall
}

func (b *fakeBGP) AddHost(ctx context.Context, addr, object string) error {
	*b.order = append(*b.order, "AddHost")
	b.addCalls = append(b.addCalls, bgpCall{ctx: ctx, ctxErr: ctx.Err(), addr: addr, object: object})
	return b.addErr
}

func (b *fakeBGP) DelHost(ctx context.Context, addr, object string) error {
	*b.order = append(*b.order, "DelHost")
	b.delCalls = append(b.delCalls, bgpCall{ctx: ctx, ctxErr: ctx.Err(), addr: addr, object: object})
	return b.delErr
}

type addIPCall struct {
	precheck, skipDAD bool
	minLifetime       []int
}

type fakeNetwork struct {
	vip.Network
	order              *[]string
	cidr, ip           string
	addIPErr, delIPErr error
	addIPCalls         []addIPCall
}

func (n *fakeNetwork) CIDR() string {
	*n.order = append(*n.order, "CIDR")
	return n.cidr
}

func (n *fakeNetwork) IP() string { return n.ip }

func (n *fakeNetwork) AddIP(precheck, skipDAD bool, minLifetime ...int) (bool, error) {
	*n.order = append(*n.order, "AddIP")
	n.addIPCalls = append(n.addIPCalls, addIPCall{precheck, skipDAD, minLifetime})
	return n.addIPErr == nil, n.addIPErr
}

func (n *fakeNetwork) DeleteIP() (bool, error) {
	*n.order = append(*n.order, "DeleteIP")
	return n.delIPErr == nil, n.delIPErr
}

type bgpCallbackTest struct {
	*healthCheckCallbacks
	bgp     fakeBGP
	network fakeNetwork
	order   []string
}

func newBGPCallbackTest(t *testing.T, ctx context.Context, gateVIP bool, startLog func()) *bgpCallbackTest {
	t.Helper()
	f := &bgpCallbackTest{}
	f.bgp.order = &f.order
	f.network = fakeNetwork{order: &f.order, cidr: "192.0.2.10/32", ip: "192.0.2.10"}
	cfg := &kubevip.Config{NodeName: "node-1", ControlPlaneHealthCheck: kubevip.HealthCheck{GateVIP: gateVIP}}
	f.healthCheckCallbacks = bgpHealthCheckCallbacks(ctx, cfg, &f.bgp, &f.network, startLog)
	f.wantCalls(t, "CIDR")
	if startLog == nil && f.startLog != nil {
		t.Error("expected nil startLog")
	}
	t.Cleanup(func() {
		for _, call := range f.network.addIPCalls {
			if call.precheck || call.skipDAD || len(call.minLifetime) != 0 {
				t.Errorf("AddIP called with %+v, want AddIP(false, false)", call)
			}
		}
		for _, call := range slices.Concat(f.bgp.addCalls, f.bgp.delCalls) {
			if call.addr != f.network.cidr || call.object != cfg.NodeName {
				t.Errorf("BGP call arguments = (%q, %q), want (%q, %q)", call.addr, call.object, f.network.cidr, cfg.NodeName)
			}
		}
		for _, call := range f.bgp.addCalls {
			if call.ctx != ctx {
				t.Error("AddHost received a different context")
			}
		}
	})
	return f
}

// wantCalls checks the operations since the last assertion, in order.
func (f *bgpCallbackTest) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.order, want) {
		t.Fatalf("calls = %v, want %v", f.order, want)
	}
	f.order = nil
}

func (f *bgpCallbackTest) unhealthy(t *testing.T, thresholdReached bool) {
	t.Helper()
	if f.onUnhealthy(thresholdReached) {
		t.Fatalf("onUnhealthy(%t) returned true", thresholdReached)
	}
}

func TestBGPHealthCheckCallbacks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		gateVIP, healthy bool
		want             []string
	}{
		{"announce", false, true, []string{"AddHost"}},
		{"add VIP before announce", true, true, []string{"AddIP", "AddHost"}},
		{"initial unhealthy", false, false, nil},
		{"initial unhealthy removes VIP", true, false, []string{"DeleteIP"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBGPCallbackTest(t, t.Context(), tc.gateVIP, nil)
			if tc.healthy {
				f.onHealthy()
			} else {
				f.unhealthy(t, false)
			}
			f.wantCalls(t, tc.want...)
		})
	}

	t.Run("retry VIP add", func(t *testing.T) {
		t.Parallel()
		f := newBGPCallbackTest(t, t.Context(), true, nil)
		f.network.addIPErr = errors.New("add VIP failed")
		f.onHealthy()
		f.wantCalls(t, "AddIP")
		f.network.addIPErr = nil
		f.onHealthy()
		f.wantCalls(t, "AddIP", "AddHost")
		f.onHealthy()
		f.wantCalls(t)
	})

	t.Run("retry announce", func(t *testing.T) {
		t.Parallel()
		f := newBGPCallbackTest(t, t.Context(), false, nil)
		f.bgp.addErr = errors.New("announce failed")
		f.onHealthy()
		f.wantCalls(t, "AddHost")
		f.bgp.addErr = nil
		f.onHealthy()
		f.wantCalls(t, "AddHost")
		f.onHealthy()
		f.wantCalls(t)
	})

	t.Run("announce after withdraw", func(t *testing.T) {
		t.Parallel()
		f := newBGPCallbackTest(t, t.Context(), false, nil)
		f.onHealthy()
		f.unhealthy(t, true)
		f.onHealthy()
		f.wantCalls(t, "AddHost", "DelHost", "AddHost")
		if f.bgp.delCalls[0].ctx != t.Context() {
			t.Error("DelHost received a different context on withdraw")
		}
	})

	t.Run("keep VIP until withdraw succeeds", func(t *testing.T) {
		t.Parallel()
		f := newBGPCallbackTest(t, t.Context(), true, nil)
		f.onHealthy()
		f.wantCalls(t, "AddIP", "AddHost")
		f.unhealthy(t, false)
		f.wantCalls(t)
		f.bgp.delErr = errors.New("withdraw failed")
		f.unhealthy(t, true)
		f.wantCalls(t, "DelHost")
		f.bgp.delErr = nil
		f.network.delIPErr = errors.New("delete VIP failed")
		f.unhealthy(t, true)
		f.wantCalls(t, "DelHost", "DeleteIP")
		f.network.delIPErr = nil
		f.unhealthy(t, true)
		f.wantCalls(t, "DeleteIP")
	})

	t.Run("logging and failure callbacks", func(t *testing.T) {
		t.Parallel()
		logs := 0
		f := newBGPCallbackTest(t, t.Context(), true, func() { logs++ })
		f.onFailure()
		if logs != 0 {
			t.Fatal("startLog called before explicit invocation")
		}
		f.startLog()
		if logs != 1 {
			t.Fatalf("startLog calls = %d, want 1", logs)
		}
		f.wantCalls(t)
	})
}

func TestBGPHealthCheckCallbacksExit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		announce, withdraw bool
		delErr             error
		want               []string
	}{
		{name: "before announce"},
		{name: "announced", announce: true, want: []string{"DelHost"}},
		{name: "withdraw error", announce: true, delErr: errors.New("withdraw failed"), want: []string{"DelHost"}},
		{name: "already withdrawn", announce: true, withdraw: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBGPCallbackTest(t, t.Context(), false, nil)
			if tc.announce {
				f.onHealthy()
				f.wantCalls(t, "AddHost")
			}
			if tc.withdraw {
				f.unhealthy(t, true)
				f.wantCalls(t, "DelHost")
			}
			f.bgp.delErr = tc.delErr
			f.onExit(t.Context())
			f.wantCalls(t, tc.want...)
		})
	}
}

func TestBGPHealthCheckLoop_WithdrawsOnExit(t *testing.T) {
	t.Parallel()

	var checks atomic.Int32
	nextProbe := make(chan struct{})
	healthcheck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch checks.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusOK)
		case 3:
			// Both previous probes and their callbacks have finished.
			close(nextProbe)
			<-r.Context().Done()
		}
	}))
	t.Cleanup(healthcheck.Close)

	cfg := &kubevip.Config{
		EnableBGP:          true,
		EnableControlPlane: true,
		NodeName:           "node-1",
		ControlPlaneHealthCheck: kubevip.HealthCheck{
			Address:          healthcheck.URL,
			PeriodSeconds:    1,
			TimeoutSeconds:   2,
			FailureThreshold: 1,
			GateVIP:          true,
		},
	}
	c, err := InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var calls []string
	bgp := &fakeBGP{order: &calls}
	network := &fakeNetwork{order: &calls, cidr: "192.0.2.10/32", ip: "192.0.2.10"}
	callbacks := bgpHealthCheckCallbacks(ctx, cfg, bgp, network, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		timing := healthCheckTiming(cfg, cfg.ControlPlaneHealthCheck.FailureThreshold)
		c.healthCheckLoop(ctx, cfg, callbacks, timing)
	}()

	select {
	case <-nextProbe:
	case <-time.After(5 * time.Second):
		t.Fatal("health check loop did not finish the unhealthy and healthy probes")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("health check loop did not stop after cancellation")
	}

	want := []string{"CIDR", "DeleteIP", "AddIP", "AddHost", "DelHost"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}

	// The loop context is cancelled by now, so the withdraw must get a different,
	// live context from the loop.
	if len(bgp.delCalls) != 1 {
		t.Fatalf("DelHost calls = %d, want 1", len(bgp.delCalls))
	}
	exitCtx := bgp.delCalls[0].ctx
	if exitCtx == ctx {
		t.Error("onExit withdrew the route with the loop context, want a fresh context")
	}
	if err := bgp.delCalls[0].ctxErr; err != nil {
		t.Errorf("onExit called DelHost with a done context: %v", err)
	}
}

// recordingHandler is a slog.Handler that records the message of every record.
type recordingHandler struct {
	mu       sync.Mutex
	messages []string
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.messages = append(h.messages, r.Message)
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

// drain returns the recorded messages and clears them.
func (h *recordingHandler) drain() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	messages := h.messages
	h.messages = nil
	return messages
}

func TestHealthCheckTiming(t *testing.T) {
	// Not parallel: it replaces the global slog default to capture the warnings.
	recorder := &recordingHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(recorder))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const (
		periodWarning    = "Invalid health check period, using default"
		thresholdWarning = "Invalid health check failure threshold, using default"
		// The defaults the ARP and BGP health checks pass in.
		arpDefaultThreshold = kubevip.DefaultControlPlaneHealthCheckFailureThreshold
		bgpDefaultThreshold = kubevip.BGPImmediateWithdrawThreshold
	)
	defaultPeriod := time.Duration(kubevip.DefaultControlPlaneHealthCheckPeriodSeconds) * time.Second

	for _, tc := range []struct {
		name              string
		period, threshold int // as configured
		defaultThreshold  int
		wantPeriod        time.Duration
		wantThreshold     int
		wantWarnings      []string
	}{
		{
			name:   "ARP keeps valid values",
			period: 7, threshold: 2, defaultThreshold: arpDefaultThreshold,
			wantPeriod: 7 * time.Second, wantThreshold: 2,
		},
		{
			name:   "ARP zero period uses the default",
			period: 0, threshold: 2, defaultThreshold: arpDefaultThreshold,
			wantPeriod: defaultPeriod, wantThreshold: 2,
			wantWarnings: []string{periodWarning},
		},
		{
			name:   "ARP negative period uses the default",
			period: -1, threshold: 2, defaultThreshold: arpDefaultThreshold,
			wantPeriod: defaultPeriod, wantThreshold: 2,
			wantWarnings: []string{periodWarning},
		},
		{
			name:   "ARP zero threshold uses the default",
			period: 7, threshold: 0, defaultThreshold: arpDefaultThreshold,
			wantPeriod: 7 * time.Second, wantThreshold: arpDefaultThreshold,
			wantWarnings: []string{thresholdWarning},
		},
		{
			name:   "ARP negative threshold uses the default",
			period: 7, threshold: -2, defaultThreshold: arpDefaultThreshold,
			wantPeriod: 7 * time.Second, wantThreshold: arpDefaultThreshold,
			wantWarnings: []string{thresholdWarning},
		},
		{
			name:   "ARP invalid period and threshold each warn",
			period: 0, threshold: 0, defaultThreshold: arpDefaultThreshold,
			wantPeriod: defaultPeriod, wantThreshold: arpDefaultThreshold,
			wantWarnings: []string{periodWarning, thresholdWarning},
		},
		{
			name:   "BGP keeps valid values",
			period: 7, threshold: 4, defaultThreshold: bgpDefaultThreshold,
			wantPeriod: 7 * time.Second, wantThreshold: 4,
		},
		{
			// With a default of 0, an unset threshold equals the default, so it is
			// valid and does not warn.
			name:   "BGP zero threshold equals the default and does not warn",
			period: 7, threshold: 0, defaultThreshold: bgpDefaultThreshold,
			wantPeriod: 7 * time.Second, wantThreshold: bgpDefaultThreshold,
		},
		{
			name:   "BGP negative threshold uses the default",
			period: 7, threshold: -1, defaultThreshold: bgpDefaultThreshold,
			wantPeriod: 7 * time.Second, wantThreshold: bgpDefaultThreshold,
			wantWarnings: []string{thresholdWarning},
		},
		{
			name:   "BGP zero period uses the default",
			period: 0, threshold: 4, defaultThreshold: bgpDefaultThreshold,
			wantPeriod: defaultPeriod, wantThreshold: 4,
			wantWarnings: []string{periodWarning},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder.drain()
			cfg := &kubevip.Config{ControlPlaneHealthCheck: kubevip.HealthCheck{
				PeriodSeconds:    tc.period,
				FailureThreshold: tc.threshold,
			}}

			got := healthCheckTiming(cfg, tc.defaultThreshold)

			if got.period != tc.wantPeriod {
				t.Errorf("period = %v, want %v", got.period, tc.wantPeriod)
			}
			if got.threshold != tc.wantThreshold {
				t.Errorf("threshold = %d, want %d", got.threshold, tc.wantThreshold)
			}
			// Other log lines are ignored: only the two warnings are the contract.
			var warnings []string
			for _, message := range recorder.drain() {
				if message == periodWarning || message == thresholdWarning {
					warnings = append(warnings, message)
				}
			}
			if !slices.Equal(warnings, tc.wantWarnings) {
				t.Errorf("warnings = %q, want %q", warnings, tc.wantWarnings)
			}
		})
	}
}

// newARPHealthCheckCallbacks builds ARP callbacks for tests that expect construction to succeed.
func newARPHealthCheckCallbacks(t *testing.T, onFailure, startLog func()) *healthCheckCallbacks {
	t.Helper()

	callbacks, err := arpHealthCheckCallbacks(onFailure, startLog)
	if err != nil {
		t.Fatalf("arpHealthCheckCallbacks() error = %v, want nil", err)
	}
	return callbacks
}

// Without onFailure a failing control plane would never make the ARP leader relinquish
// leadership, so construction must fail instead of returning callbacks that do nothing.
func TestARPHealthCheckCallbacks_RequiresOnFailure(t *testing.T) {
	t.Parallel()

	callbacks, err := arpHealthCheckCallbacks(nil, func() {})
	if err == nil {
		t.Fatal("arpHealthCheckCallbacks(nil, ...) error = nil, want an error")
	}
	if callbacks != nil {
		t.Errorf("arpHealthCheckCallbacks(nil, ...) callbacks = %+v, want nil", callbacks)
	}
}

// Every callback healthCheckLoop calls unconditionally must be set. startLog is optional.
func TestARPHealthCheckCallbacks_SetsAllRequiredCallbacks(t *testing.T) {
	t.Parallel()

	callbacks := newARPHealthCheckCallbacks(t, func() {}, nil)

	if callbacks.onHealthy == nil || callbacks.onUnhealthy == nil || callbacks.onExit == nil || callbacks.onFailure == nil {
		t.Errorf("a required callback is nil: %+v", callbacks)
	}
}

// onUnhealthy returning true is what asks healthCheckLoop to stop and call
// onFailure. The callback itself must not relinquish.
func TestARPHealthCheckCallbacks_OnUnhealthyStopsOnlyAtThreshold(t *testing.T) {
	t.Parallel()

	var failures atomic.Int32
	callbacks := newARPHealthCheckCallbacks(t, func() { failures.Add(1) }, nil)

	if callbacks.onUnhealthy(false) {
		t.Error("onUnhealthy(false) = true, want false below the threshold")
	}
	if !callbacks.onUnhealthy(true) {
		t.Error("onUnhealthy(true) = false, want true at the threshold")
	}
	if n := failures.Load(); n != 0 {
		t.Errorf("onFailure ran %d time(s) from onUnhealthy, want 0: the loop calls it once it stops", n)
	}
}
