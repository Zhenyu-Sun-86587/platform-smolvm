package runtime

import "testing"

func TestDefaultLifecyclePolicyProtectsActiveMachines(t *testing.T) {
	policy := DefaultLifecyclePolicy()
	if !policy.AutoStandby || policy.StandbyAfter != 300 || !policy.AutoHibernate || policy.HibernateAfter != 1800 {
		t.Fatalf("unexpected default idle policy: %+v", policy)
	}
	activity := policy.Activity
	if !activity.Tasks || !activity.Exec || !activity.Inbound || !activity.Outbound || !activity.Leases {
		t.Fatalf("unexpected activity protection: %+v", activity)
	}
}
