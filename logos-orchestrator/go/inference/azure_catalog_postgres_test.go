package inference

import (
	"fmt"
	"testing"
	"time"
)

func TestAzureCatalogRouteReadiness(t *testing.T) {
	f := newRoutingFixture(t)
	f.exec("UPDATE providers SET provider_type='cloud',cloud_provider_type='azure',base_url='https://sample.invalid',privacy_level='CLOUD_IN_EU_BY_US_PROVIDER' WHERE id=$1", f.provider)
	a := API{}
	for _, tc := range []struct {
		name      string
		endpoint  any
		route     string
		available bool
	}{
		{"absent", nil, fmt.Sprintf("model:%d", f.model), false},
		{"truncated", "https://sample.invalid/openai/deployments/", fmt.Sprintf("model:%d", f.model), false},
		{"named", "https://sample.invalid/openai/deployments/sample/chat/completions?api-version=fixture", "route:sample", true},
		{"withdrawn", nil, fmt.Sprintf("model:%d", f.model), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.exec("UPDATE model_provider SET endpoint=$1 WHERE provider_id=$2 AND model_id=$3", tc.endpoint, f.provider, f.model)
			list, fault := allowedDeployments(t.Context(), f.candidates, f.key.ID)
			if fault != nil || len(list) != 1 || list[0].azureRoute != tc.route {
				t.Fatalf("route=%+v want=%q err=%v", list, tc.route, fault)
			}
			if _, available := a.routingReadiness(list[0], time.Now(), nil); available != tc.available {
				t.Errorf("routing readiness=%v, want %v", available, tc.available)
			}
		})
	}
}
