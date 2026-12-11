package atlas

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const defaultHealthCheckTimeout = 3 * time.Second

// registerHealthRoutes adds /healthz, /livez, and /readyz under the
// service base group. When server.Name is empty the routes sit at the
// engine root; when set (e.g. "account") they sit at "/account/…", which
// lines up with path-prefix ingresses/gateways that forward "/account/*"
// to this service. Point k8s probes at the same path the service actually
// serves — probes hit pod:port directly, so the prefixed path works the
// same as root.
func (a *Atlas) registerHealthRoutes() {
	g := a.srv.group()
	g.GET("/healthz", a.healthzHandler)
	g.GET("/livez", a.livezHandler)
	g.GET("/readyz", a.readyzHandler)
}

// pillarStatus holds the health status and latency for a single pillar.
type pillarStatus struct {
	Status  string `json:"status"`
	Latency string `json:"latency"`
}

// healthzHandler returns the aggregated health status of all Pillars
// that implement HealthChecker.
func (a *Atlas) healthzHandler(c *gin.Context) {
	overall, pillars := a.checkHealth(c)
	status := http.StatusOK
	if overall != "healthy" {
		status = http.StatusServiceUnavailable
	}
	resp := gin.H{"status": overall}
	// Only expose the per-pillar breakdown when explicitly enabled, so an
	// unauthenticated caller cannot enumerate backends or their up/down state.
	if a.coreCfg.Health.ShowDetails && len(pillars) > 0 {
		resp["pillars"] = pillars
	}
	c.JSON(status, resp)
}

// livezHandler always returns 200 — indicates the process is alive.
func (a *Atlas) livezHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "healthy"})
}

// readyzHandler reports whether this instance should receive traffic, based
// solely on its lifecycle readiness state (starting/ready/draining). It does
// NOT aggregate shared external dependencies — that is /healthz — so that a
// blip in a shared dependency does not drain every replica at once.
func (a *Atlas) readyzHandler(c *gin.Context) {
	state := a.readinessValue()
	if state == readinessReady {
		c.JSON(http.StatusOK, gin.H{"status": state.String()})
		return
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"status": state.String()})
}

// checkHealth probes all HealthChecker Pillars concurrently with a bounded
// per-pillar timeout and returns overall status plus per-pillar results.
func (a *Atlas) checkHealth(c *gin.Context) (string, map[string]pillarStatus) {
	type namedChecker struct {
		name    string
		checker HealthChecker
	}
	var checkers []namedChecker
	for _, p := range a.registry.Pillars() {
		if hc, ok := p.(HealthChecker); ok {
			checkers = append(checkers, namedChecker{name: p.Name(), checker: hc})
		}
	}
	if len(checkers) == 0 {
		return "healthy", nil
	}

	timeout := a.coreCfg.Health.Timeout
	if timeout <= 0 {
		timeout = defaultHealthCheckTimeout
	}

	pillars := make(map[string]pillarStatus, len(checkers))
	overall := "healthy"
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	parentCtx := c.Request.Context()

	for _, nc := range checkers {
		wg.Add(1)
		go func(name string, hc HealthChecker) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(parentCtx, timeout)
			defer cancel()

			start := time.Now()
			healthy := true
			func() {
				defer func() {
					if recover() != nil {
						healthy = false
					}
				}()
				if err := hc.Health(ctx); err != nil {
					healthy = false
				}
			}()
			latency := time.Since(start)

			ps := pillarStatus{
				Status:  "healthy",
				Latency: latency.String(),
			}
			if !healthy {
				ps.Status = "unhealthy"
			}

			mu.Lock()
			pillars[name] = ps
			if !healthy {
				overall = "unhealthy"
			}
			mu.Unlock()
		}(nc.name, nc.checker)
	}
	wg.Wait()

	return overall, pillars
}
