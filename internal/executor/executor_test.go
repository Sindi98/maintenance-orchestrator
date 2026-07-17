package executor

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Sindi98/maintenance-orchestrator/api/v1alpha1"
)

// DeletionTimestamp marks the END of the graceful deletion period, so a pod is
// stuck only once now is past DeletionTimestamp + slack — the grace period must
// not be added a second time.
func TestTerminatingTooLong(t *testing.T) {
	base := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	grace := int64(30)
	pod := &corev1.Pod{}
	dt := metav1.NewTime(base)
	pod.DeletionTimestamp = &dt
	pod.DeletionGracePeriodSeconds = &grace

	if terminatingTooLong(pod, base.Add(stuckGraceSlack-time.Second)) {
		t.Error("pod within slack must not be stuck")
	}
	if !terminatingTooLong(pod, base.Add(stuckGraceSlack+time.Second)) {
		t.Error("pod past deadline+slack must be stuck (grace not double-counted)")
	}
	if terminatingTooLong(&corev1.Pod{}, base) {
		t.Error("non-terminating pod must never be stuck")
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name                                         string
		blocking, evictable, pdbBlocked, errs, stuck int32
		wantReason                                   string
	}{
		{"drained", 0, 0, 0, 0, 0, ""},
		{"pdb wins", 3, 3, 1, 1, 1, v1alpha1.BlockPDB},
		{"errors", 3, 3, 0, 2, 0, v1alpha1.BlockEvictionError},
		{"stuck", 2, 0, 0, 0, 2, v1alpha1.BlockStuckTermination},
		{"terminating within grace", 2, 0, 0, 0, 0, ""},
		{"in progress", 2, 2, 0, 0, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reason, _ := classify(c.blocking, c.evictable, c.pdbBlocked, c.errs, c.stuck)
			if reason != c.wantReason {
				t.Errorf("classify = %q, want %q", reason, c.wantReason)
			}
		})
	}
}
