package inference

import "testing"

func TestVirtualModelPrivacy(t *testing.T) {
	for _, tc := range []struct {
		spec, initial, want string
		stored              bool
	}{
		{"logos-v1.0", "LOCAL", "LOCAL", true},
		{"LOGOS-V1.0__policy_default=true__policy_privacy=LOCAL", "CLOUD_IN_EU_BY_EU_PROVIDER", "CLOUD_IN_EU_BY_EU_PROVIDER", true},
		{"logos-v1.0__policy_default=false__policy_privacy=LOCAL", "CLOUD_IN_EU_BY_US_PROVIDER", "LOCAL", true},
		{"logos-v1.0__policy_default=false_privacy=THIRD_PARTY_HARDWARE_cost=LOW", "LOCAL", "LOCAL", true},
		{"logos-v1.0__policy_default=false_privacy=THIRD_PARTY_HARDWARE__extra=value", "CLOUD_NOT_IN_EU_BY_US_PROVIDER", "THIRD_PARTY_HARDWARE", false},
		{"logos-v1.0__policy_default=false", "LOCAL", "", true},
		{"logos-v1.0__policy_default=off", "LOCAL", "", true},
		{"logos-v1.0__policy_invalid=on", "LOCAL", "", false},
		{"logos-v1.0__policy_default=false_privacy=UNKNOWN", "LOCAL", "", false},
		{"logos-v1.0__broken", "LOCAL", "", false},
	} {
		p := policy{privacy: tc.initial}
		err := p.applyVirtual(tc.spec, tc.stored)
		if tc.want == "" {
			if err == nil || err.code != 400 {
				t.Error(tc.spec, err)
			}
		} else if err != nil || p.privacy != tc.want {
			t.Error(tc.spec, p, err)
		}
	}
}
