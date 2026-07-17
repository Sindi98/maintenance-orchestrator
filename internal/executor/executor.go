// Package executor performs the mechanical side of a node drain: cordon, a single
// round of policy/v1 evictions (optionally force-delete when policy permits),
// progress accounting with block-reason classification, and uncordon. The
// controller owns the per-node phase machine and timeouts and calls these
// operations once per reconcile (poll-and-requeue).
package executor

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Sindi98/maintenance-orchestrator/api/v1alpha1"
	"github.com/Sindi98/maintenance-orchestrator/internal/kube"
)

// stuckGraceSlack is how long past a pod's deletion deadline we wait before
// classifying it as stuck terminating. The deadline itself (DeletionTimestamp)
// already accounts for the pod's grace period.
const stuckGraceSlack = 30 * time.Second

// Executor performs cordon/evict/uncordon operations.
type Executor struct {
	Client *kube.Client
}

// New constructs an Executor.
func New(c *kube.Client) *Executor {
	return &Executor{Client: c}
}

// Options tunes a single eviction round.
type Options struct {
	// Force switches from the eviction API to delete-based removal, bypassing
	// PodDisruptionBudgets. Pods keep their own termination grace period; only
	// pods already stuck terminating past their deadline are removed with grace 0.
	// The caller must have verified the policy permits it.
	Force bool
	// Now is injected for deterministic stuck-termination detection in tests.
	Now time.Time
}

// EvictResult reports the outcome of one EvictOnce round.
type EvictResult struct {
	// Blocking is the number of drain-blocking pods still present on the node
	// (managed/naked pods that are not DaemonSet/mirror and not yet gone),
	// including pods already terminating.
	Blocking int32
	// Evictable is how many of those were eligible for an eviction POST this round.
	Evictable int32
	// Evicted is how many evictions/deletes were successfully requested this round.
	Evicted int32
	// BlockReason classifies why the node is not progressing, when it is not.
	// Empty means the node is draining normally or already drained.
	BlockReason string
	// Message is a human-readable detail accompanying BlockReason.
	Message string
}

// Cordon marks the node unschedulable (idempotent).
func (e *Executor) Cordon(ctx context.Context, nodeName string) error {
	node, err := e.Client.GetNode(ctx, nodeName)
	if err != nil {
		return err
	}
	return e.Client.Cordon(ctx, node)
}

// Uncordon marks the node schedulable again (idempotent). A missing node is a no-op.
func (e *Executor) Uncordon(ctx context.Context, nodeName string) error {
	node, err := e.Client.GetNode(ctx, nodeName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return e.Client.Uncordon(ctx, node)
}

// ReplaceOutcome tells the caller what Replace did, distinguishing "the node
// object is already gone" (replacement already under way or done — keep
// waiting) from "the node exists but no Machine backs it" (permanent failure).
type ReplaceOutcome int

const (
	// ReplaceStarted means the backing Machine was found and its deletion requested.
	ReplaceStarted ReplaceOutcome = iota
	// ReplaceNodeGone means the node object no longer exists; a previous attempt
	// most likely already deleted the Machine.
	ReplaceNodeGone
	// ReplaceNoMachine means the node exists but no Machine backs it, so
	// replacement can never succeed.
	ReplaceNoMachine
)

// Replace deletes the node's backing Machine so its owning MachineSet recreates
// it at the pool's version. It reports the Machine acted on (for audit) and how
// the attempt went.
func (e *Executor) Replace(ctx context.Context, nodeName string, api v1alpha1.MachineAPI) (kube.MachineRef, ReplaceOutcome, error) {
	node, err := e.Client.GetNode(ctx, nodeName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return kube.MachineRef{}, ReplaceNodeGone, nil
		}
		return kube.MachineRef{}, ReplaceNoMachine, err
	}
	ref, err := e.Client.FindMachine(ctx, node, api)
	if err != nil {
		return kube.MachineRef{}, ReplaceNoMachine, err
	}
	if ref == nil {
		return kube.MachineRef{}, ReplaceNoMachine, nil
	}
	if err := e.Client.DeleteMachine(ctx, *ref); err != nil {
		return *ref, ReplaceStarted, err
	}
	return *ref, ReplaceStarted, nil
}

// NodeGone reports whether the node object no longer exists in the API.
func (e *Executor) NodeGone(ctx context.Context, nodeName string) (bool, error) {
	_, err := e.Client.GetNode(ctx, nodeName)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// EvictOnce evicts every currently-evictable pod on the node once and reports
// progress. It never blocks waiting for terminations; the controller re-checks on
// the next reconcile. A 429 from the eviction API (a PDB) is recorded, not retried
// in a hot loop.
func (e *Executor) EvictOnce(ctx context.Context, nodeName string, opts Options) (EvictResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	pods, err := e.Client.ListPodsOnNode(ctx, nodeName)
	if err != nil {
		return EvictResult{}, err
	}

	var res EvictResult
	var pdbBlocked, evictErrors, stuck int32

	for i := range pods {
		pod := &pods[i]
		if !kube.IsDrainBlocking(pod) {
			continue
		}
		res.Blocking++

		if kube.IsTerminating(pod) {
			if terminatingTooLong(pod, now) {
				// With Force, a pod stuck past its termination deadline (e.g. a dead
				// kubelet never confirming the deletion) is removed with grace 0 so
				// the drain can finish; without Force it blocks the node.
				if opts.Force {
					if err := e.forceDelete(ctx, pod); err == nil {
						res.Evicted++
						continue
					}
				}
				stuck++
			}
			continue
		}

		res.Evictable++
		if err := e.removePod(ctx, pod, opts); err != nil {
			switch kube.ClassifyEvictionError(err) {
			case v1alpha1.BlockPDB:
				pdbBlocked++
			case "":
				// NotFound: the pod is already gone; count it as progress.
				res.Evicted++
			default:
				evictErrors++
			}
			continue
		}
		res.Evicted++
	}

	res.BlockReason, res.Message = classify(res.Blocking, res.Evictable, pdbBlocked, evictErrors, stuck)
	return res, nil
}

// removePod evicts (or, when Force is set, deletes) a single pod. The force
// delete keeps the pod's own termination grace period: Force bypasses PDBs,
// not graceful shutdown (grace 0 is reserved for stuck-terminating pods).
func (e *Executor) removePod(ctx context.Context, pod *corev1.Pod, opts Options) error {
	if opts.Force {
		err := e.Client.Delete(ctx, pod)
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return e.Client.Evict(ctx, pod, nil)
}

// forceDelete removes a pod immediately (grace 0). A missing pod is a no-op.
func (e *Executor) forceDelete(ctx context.Context, pod *corev1.Pod) error {
	err := e.Client.Delete(ctx, pod, client.GracePeriodSeconds(0))
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// classify maps eviction-round counters to a block reason. When the node is still
// making normal progress (pods evicted, none stuck) the reason is empty.
func classify(blocking, evictable, pdbBlocked, evictErrors, stuck int32) (string, string) {
	switch {
	case blocking == 0:
		return "", ""
	case pdbBlocked > 0:
		return v1alpha1.BlockPDB, "eviction denied by a PodDisruptionBudget"
	case evictErrors > 0:
		return v1alpha1.BlockEvictionError, "the eviction API returned errors"
	case stuck > 0:
		return v1alpha1.BlockStuckTermination, "pods are stuck terminating past their grace period"
	case evictable == 0:
		// Pods remain but none are evictable and none are classified stuck:
		// they are terminating within grace; keep draining.
		return "", "waiting for pods to terminate"
	default:
		return "", "eviction in progress"
	}
}

// terminatingTooLong reports whether a terminating pod has exceeded its
// deletion deadline plus a fixed slack and should be treated as stuck.
// DeletionTimestamp is the time the graceful deletion period ends (it already
// includes the grace period), so only the slack is added on top.
func terminatingTooLong(pod *corev1.Pod, now time.Time) bool {
	if pod.DeletionTimestamp == nil {
		return false
	}
	return now.After(pod.DeletionTimestamp.Add(stuckGraceSlack))
}
