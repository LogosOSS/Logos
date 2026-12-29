package inference

import (
	"context"
	"net/http"
	"slices"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

type benchmarkKey struct{}

// BenchmarkTarget is constructed by the private benchmark endpoint after validating
// the signed job and the database deployment. Live dispatch rechecks its ownership.
type BenchmarkTarget struct {
	Job, Model, Provider int64
	Name, ProviderName   string
	Reservation          *worker.BenchmarkReservation
}

// ServeBenchmark executes a job-scoped request with the normal worker stream,
// timeout, cancellation and settlement machinery.
func (a *API) ServeBenchmark(w http.ResponseWriter, r *http.Request, path string, t BenchmarkTarget) {
	if t.Job <= 0 || t.Model <= 0 || t.Provider <= 0 || t.Name == "" || t.Reservation == nil || !t.Reservation.Current() || !slices.Contains([]string{"v1/messages", "v1/chat/completions"}, path) {
		identity.PublicError(w, 409, "Benchmark no longer owns its worker")
		return
	}
	ctx := context.WithValue(t.Reservation.Context(r.Context()), benchmarkKey{}, t)
	caller := identity.Caller{ID: -int(t.Job), Name: "internal-model-benchmark", Kind: "internal", Environment: "model-provider-benchmark", LogLevel: "FULL", BatchLine: true}
	a.execute(w, r.WithContext(ctx), path, caller, time.Now(), false)
}

func (a *API) benchmarkDeployment(ctx context.Context, t BenchmarkTarget, model string) ([]deployment, *fault) {
	if model != t.Name || !t.Reservation.Current() {
		return nil, &fault{409, "Benchmark provider restarted or disconnected"}
	}
	var valid bool
	err := a.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM jobs j JOIN model_provider mp ON mp.id=(j.request_payload->>'model_provider_id')::integer JOIN models m ON m.id=mp.model_id JOIN providers p ON p.id=mp.provider_id WHERE j.id=$1 AND j.environment='model-provider-benchmark' AND j.status='running' AND coalesce(j.request_payload->>'recovery_fenced','false')!='true' AND m.id=$2 AND p.id=$3 AND m.name=$4 AND lower(replace(p.provider_type::text,'_',''))='logosnode')`, t.Job, t.Model, t.Provider, t.Name).Scan(&valid)
	if err != nil {
		return nil, &fault{503, "Benchmark database unavailable"}
	}
	if !valid {
		return nil, &fault{409, "Benchmark job is no longer running"}
	}
	return []deployment{{model: t.Model, provider: t.Provider, name: t.Name, kind: "logosnode", providerName: t.ProviderName, priority: worker.QueuePriority{Value: 1}}}, nil
}
