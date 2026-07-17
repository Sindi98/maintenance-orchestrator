package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/Sindi98/maintenance-orchestrator/api/v1alpha1"
	"github.com/Sindi98/maintenance-orchestrator/internal/approval"
	"github.com/Sindi98/maintenance-orchestrator/internal/audit"
	"github.com/Sindi98/maintenance-orchestrator/internal/metrics"
	"github.com/Sindi98/maintenance-orchestrator/internal/planner"
	"github.com/Sindi98/maintenance-orchestrator/internal/policy"
	"github.com/Sindi98/maintenance-orchestrator/internal/preflight"
)

// reconcileValidating resolves the target, runs preflight, builds the plan and
// routes to Blocked / DryRun-complete / AwaitingApproval / Planned.
func (r *MaintenanceRequestReconciler) reconcileValidating(ctx context.Context, mr *v1alpha1.MaintenanceRequest, pol *policy.Effective) (ctrl.Result, error) {
	// A Blocked request re-validates through here; remember that so the audit
	// records and metrics below only fire on the transition into Blocked, not on
	// every re-validation poll.
	wasBlocked := mr.Status.Phase == v1alpha1.PhaseBlocked

	target, err := r.resolveTarget(ctx, mr)
	if err != nil {
		if isPermanentTargetError(err) {
			return r.fail(ctx, mr, "TargetResolution", err.Error())
		}
		return ctrl.Result{}, err
	}
	if len(target.Nodes) == 0 && len(target.Missing) == 0 {
		setCondition(mr, v1alpha1.CondValidated, metav1.ConditionTrue, "NoTargets", "no nodes matched the target")
		return r.complete(ctx, mr, "no matching nodes; nothing to do")
	}

	results, err := r.runPreflight(ctx, mr, pol, target)
	if err != nil {
		return ctrl.Result{}, err
	}
	mr.Status.Preflight = results
	if !wasBlocked {
		for _, code := range preflight.FailCodes(results) {
			metrics.PreflightFailuresTotal.WithLabelValues(code).Inc()
		}
		r.audit.Record(mr, corev1.EventTypeNormal, audit.ActionPreflightCompleted,
			fmt.Sprintf("preflight completed: %d checks, worst=%s", len(results), preflight.Worst(results)), nil)
	}

	if preflight.HasFail(results) {
		setCondition(mr, v1alpha1.CondGuardrailViolation, metav1.ConditionTrue, "PreflightFailed", "one or more preflight checks failed")
		// DryRun never mutates, so a failing preflight does not need to hold it:
		// the report (preflight results + conditions) is the deliverable.
		if mr.Spec.Mode == v1alpha1.ModeDryRun {
			setCondition(mr, v1alpha1.CondValidated, metav1.ConditionFalse, "PreflightFailed", "preflight checks failed; see status.preflight")
			return r.complete(ctx, mr, "dry-run completed: preflight checks failed")
		}
		setCondition(mr, v1alpha1.CondValidated, metav1.ConditionFalse, "PreflightFailed", "blocked by failed preflight checks")
		mr.Status.Phase = v1alpha1.PhaseBlocked
		mr.Status.Message = "blocked by failed preflight checks"
		if !wasBlocked {
			metrics.BlockedDrainsTotal.WithLabelValues("Preflight").Inc()
			r.audit.Record(mr, corev1.EventTypeWarning, audit.ActionBlocked, "blocked by failed preflight checks", nil)
		}
		if err := r.updateStatus(ctx, mr); err != nil {
			return ctrl.Result{}, err
		}
		r.refreshActiveGauge(ctx)
		return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
	}
	setCondition(mr, v1alpha1.CondGuardrailViolation, metav1.ConditionFalse, "PreflightPassed", "no failing preflight checks")
	setCondition(mr, v1alpha1.CondValidated, metav1.ConditionTrue, "Validated", "preflight checks passed")

	plan, err := r.planner.Build(ctx, planner.Input{Request: mr, Policy: pol, Nodes: target.Nodes})
	if err != nil {
		return ctrl.Result{}, err
	}
	mr.Status.Plan = plan
	r.audit.Record(mr, corev1.EventTypeNormal, audit.ActionPlanGenerated, "execution plan generated", planFields(plan))

	// DryRun: the plan is the deliverable; finish.
	if mr.Spec.Mode == v1alpha1.ModeDryRun {
		setCondition(mr, v1alpha1.CondPlanned, metav1.ConditionTrue, "DryRun", "dry-run plan generated")
		return r.complete(ctx, mr, "dry-run completed")
	}

	// Advisory never drains, so approval gates do not apply to it.
	if mr.Spec.Mode == v1alpha1.ModeAdvisory {
		mr.Status.Phase = v1alpha1.PhasePlanned
		mr.Status.Message = "advisory: monitoring"
		if err := r.updateStatus(ctx, mr); err != nil {
			return ctrl.Result{}, err
		}
		return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
	}

	// Drain approval gate.
	effPolicy := pol.ApprovalPolicy(mr.Spec.Approval.Policy)
	if approval.RequiresGate(effPolicy, v1alpha1.GateDrain) {
		res, decision := approval.Evaluate(effPolicy, mr.Spec.Approval, v1alpha1.GateDrain)
		switch res {
		case approval.Rejected:
			r.recordDecision(mr, decision, audit.ActionApprovalDenied)
			// Rejected before any node was touched; nothing to release.
			return r.cancel(ctx, mr, "drain rejected at approval gate", false)
		case approval.Approved:
			r.recordDecision(mr, decision, audit.ActionApprovalGranted)
			setCondition(mr, v1alpha1.CondApproved, metav1.ConditionTrue, "Approved", "drain gate approved")
		default: // Pending
			mr.Status.ApprovalGate = v1alpha1.GateDrain
			mr.Status.Phase = v1alpha1.PhaseAwaitingApproval
			mr.Status.Message = "awaiting drain approval"
			setCondition(mr, v1alpha1.CondApproved, metav1.ConditionFalse, "AwaitingApproval", "drain gate pending")
			r.audit.Record(mr, corev1.EventTypeNormal, audit.ActionApprovalRequested, "awaiting drain approval", map[string]string{"gate": string(v1alpha1.GateDrain)})
			if err := r.updateStatus(ctx, mr); err != nil {
				return ctrl.Result{}, err
			}
			r.refreshActiveGauge(ctx)
			return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
		}
	}

	mr.Status.Phase = v1alpha1.PhasePlanned
	mr.Status.Message = "validated; planning"
	if err := r.updateStatus(ctx, mr); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

// reconcileAwaitingApproval waits for the pending gate decision (Drain or Uncordon).
func (r *MaintenanceRequestReconciler) reconcileAwaitingApproval(ctx context.Context, mr *v1alpha1.MaintenanceRequest, pol *policy.Effective) (ctrl.Result, error) {
	gate := mr.Status.ApprovalGate
	if gate == "" {
		gate = v1alpha1.GateDrain
	}
	effPolicy := pol.ApprovalPolicy(mr.Spec.Approval.Policy)
	res, decision := approval.Evaluate(effPolicy, mr.Spec.Approval, gate)

	switch res {
	case approval.Approved:
		r.recordDecision(mr, decision, audit.ActionApprovalGranted)
		setCondition(mr, v1alpha1.CondApproved, metav1.ConditionTrue, "Approved", fmt.Sprintf("%s gate approved", gate))
		mr.Status.ApprovalGate = ""
		mr.Status.Phase = nextPhaseAfterGate(gate)
		mr.Status.Message = fmt.Sprintf("%s approved; proceeding", gate)
	case approval.Rejected:
		r.recordDecision(mr, decision, audit.ActionApprovalDenied)
		// Do not release nodes: rejecting the Uncordon gate means the approver
		// wants drained nodes to stay cordoned. (A Drain-gate rejection happens
		// before any node is cordoned, so there is nothing to release either way.)
		return r.cancel(ctx, mr, fmt.Sprintf("%s rejected at approval gate", gate), false)
	case approval.NotRequired:
		mr.Status.ApprovalGate = ""
		mr.Status.Phase = nextPhaseAfterGate(gate)
		mr.Status.Message = "approval no longer required; proceeding"
	default: // Pending
		return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
	}

	if err := r.updateStatus(ctx, mr); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

// reconcilePlanned (re)builds the plan, enforces the window, and starts execution.
func (r *MaintenanceRequestReconciler) reconcilePlanned(ctx context.Context, mr *v1alpha1.MaintenanceRequest, pol *policy.Effective) (ctrl.Result, error) {
	target, err := r.resolveTarget(ctx, mr)
	if err != nil {
		if isPermanentTargetError(err) {
			return r.fail(ctx, mr, "TargetResolution", err.Error())
		}
		return ctrl.Result{}, err
	}
	plan, err := r.planner.Build(ctx, planner.Input{Request: mr, Policy: pol, Nodes: target.Nodes})
	if err != nil {
		return ctrl.Result{}, err
	}
	mr.Status.Plan = plan
	setCondition(mr, v1alpha1.CondPlanned, metav1.ConditionTrue, "Planned",
		fmt.Sprintf("plan: %d node(s), risk %d/100", plan.TotalNodes, plan.RiskScore))

	// Advisory never mutates: refresh preflight + plan and keep advising, moving
	// to Blocked (and back) as guardrail status changes.
	if mr.Spec.Mode == v1alpha1.ModeAdvisory {
		results, err := r.runPreflight(ctx, mr, pol, target)
		if err != nil {
			return ctrl.Result{}, err
		}
		mr.Status.Preflight = results
		if preflight.HasFail(results) {
			return r.blockOnPreflight(ctx, mr)
		}
		setCondition(mr, v1alpha1.CondGuardrailViolation, metav1.ConditionFalse, "PreflightPassed", "no failing preflight checks")
		mr.Status.Message = "advisory: plan refreshed (no mutation)"
		if err := r.updateStatus(ctx, mr); err != nil {
			return ctrl.Result{}, err
		}
		return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
	}

	if plan.TotalNodes == 0 {
		return r.complete(ctx, mr, "no matching nodes; nothing to do")
	}

	// Maintenance window gate.
	open, err := preflight.WindowsOpen(mr, pol.Spec, time.Now())
	if err != nil {
		return r.fail(ctx, mr, "InvalidWindow", err.Error())
	}
	if !open {
		setCondition(mr, v1alpha1.CondWindowOpen, metav1.ConditionFalse, "WindowClosed", "outside maintenance window")
		mr.Status.Message = "waiting for maintenance window"
		if next, ok := preflight.NextWindowOpening(mr, pol.Spec, time.Now()); ok {
			mr.Status.Message = "waiting for maintenance window (next opening " + next.Format(time.RFC3339) + ")"
		}
		if err := r.updateStatus(ctx, mr); err != nil {
			return ctrl.Result{}, err
		}
		return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
	}
	setCondition(mr, v1alpha1.CondWindowOpen, metav1.ConditionTrue, "WindowOpen", "within maintenance window")

	if len(mr.Status.Nodes) == 0 {
		// Last-line defense: approval or window waits can be long, and the target
		// set was just re-resolved — re-run preflight so execution never starts
		// against nodes the guardrails would no longer allow.
		results, err := r.runPreflight(ctx, mr, pol, target)
		if err != nil {
			return ctrl.Result{}, err
		}
		mr.Status.Preflight = results
		if preflight.HasFail(results) {
			return r.blockOnPreflight(ctx, mr)
		}
		mr.Status.Nodes = initNodeStatuses(plan)
	}
	now := metav1.Now()
	if mr.Status.StartTime == nil {
		mr.Status.StartTime = &now
	}
	mr.Status.Phase = v1alpha1.PhaseExecuting
	mr.Status.Message = "executing"
	setCondition(mr, v1alpha1.CondExecuting, metav1.ConditionTrue, "Executing", "draining nodes")
	recomputeSummary(mr)
	if err := r.updateStatus(ctx, mr); err != nil {
		return ctrl.Result{}, err
	}
	r.refreshActiveGauge(ctx)
	return ctrl.Result{Requeue: true}, nil
}

// runPreflight executes the preflight engine against an already-resolved target.
func (r *MaintenanceRequestReconciler) runPreflight(ctx context.Context, mr *v1alpha1.MaintenanceRequest, pol *policy.Effective, target resolvedTarget) ([]v1alpha1.PreflightCheckResult, error) {
	return r.preflight.Run(ctx, preflight.Input{
		Request:      mr,
		Policy:       pol,
		Nodes:        target.Nodes,
		Universe:     target.Universe,
		MissingNodes: target.Missing,
		Now:          time.Now(),
	})
}

// blockOnPreflight moves the request to Blocked because of failing preflight
// checks. Audit records and metrics fire only when this is a transition into
// Blocked, so a request that stays blocked does not spam them on every poll.
func (r *MaintenanceRequestReconciler) blockOnPreflight(ctx context.Context, mr *v1alpha1.MaintenanceRequest) (ctrl.Result, error) {
	transition := mr.Status.Phase != v1alpha1.PhaseBlocked
	setCondition(mr, v1alpha1.CondGuardrailViolation, metav1.ConditionTrue, "PreflightFailed", "one or more preflight checks failed")
	mr.Status.Phase = v1alpha1.PhaseBlocked
	mr.Status.Message = "blocked by failed preflight checks"
	if transition {
		metrics.BlockedDrainsTotal.WithLabelValues("Preflight").Inc()
		r.audit.Record(mr, corev1.EventTypeWarning, audit.ActionBlocked, "blocked by failed preflight checks", nil)
	}
	if err := r.updateStatus(ctx, mr); err != nil {
		return ctrl.Result{}, err
	}
	r.refreshActiveGauge(ctx)
	return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
}

// reconcilePaused holds the request until spec.pause clears, then resumes.
func (r *MaintenanceRequestReconciler) reconcilePaused(ctx context.Context, mr *v1alpha1.MaintenanceRequest) (ctrl.Result, error) {
	if mr.Spec.Pause {
		return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
	}
	r.audit.Record(mr, corev1.EventTypeNormal, audit.ActionResumed, "request resumed", nil)
	mr.Status.Phase = resumePhase(mr)
	mr.Status.Message = "resumed"
	if err := r.updateStatus(ctx, mr); err != nil {
		return ctrl.Result{}, err
	}
	r.refreshActiveGauge(ctx)
	return ctrl.Result{Requeue: true}, nil
}

// reconcileBlocked retries execution-time blocks (within the global timeout) or
// re-validates a preflight-time block.
func (r *MaintenanceRequestReconciler) reconcileBlocked(ctx context.Context, mr *v1alpha1.MaintenanceRequest, pol *policy.Effective) (ctrl.Result, error) {
	if r.globalTimedOut(mr) {
		return r.fail(ctx, mr, "Timeout", "global timeout exceeded while blocked")
	}

	if mr.Status.Plan != nil && len(mr.Status.Nodes) > 0 {
		// A retry re-starts work on the node, so it honors the same gates as a
		// fresh start: the maintenance window and the effective concurrency cap.
		if open, err := preflight.WindowsOpen(mr, pol.Spec, time.Now()); err != nil || !open {
			mr.Status.Message = "blocked; waiting for maintenance window to retry"
			if err := r.updateStatus(ctx, mr); err != nil {
				return ctrl.Result{}, err
			}
			return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
		}
		concurrency := pol.Concurrency(mr.Spec.MaxConcurrent)

		var retried int32
		now := metav1.Now()
		for i := range mr.Status.Nodes {
			ns := &mr.Status.Nodes[i]
			if ns.Phase != v1alpha1.NodeBlocked || retried >= concurrency {
				continue
			}
			// The retry path depends on why the node blocked: a replacement
			// timeout happened AFTER its Machine was deleted, so the node must
			// resume waiting for its replacement — re-draining it would re-run
			// the whole replacement flow against a node that may already be gone.
			// Drain-time blocks (PDB, eviction errors, stuck terminations, drain
			// timeout) restart from Cordoning so the cordon is re-asserted before
			// evictions resume.
			if ns.BlockReason == v1alpha1.BlockReplaceTimeout {
				ns.Phase = v1alpha1.NodeAwaitingReplacement
				ns.Message = "retrying: awaiting replacement node"
			} else {
				ns.Phase = v1alpha1.NodeCordoning
				ns.Message = "retrying after block"
			}
			ns.BlockReason = ""
			ns.StartTime = &now
			ns.EndTime = nil
			retried++
		}
		if retried == 0 {
			return r.requeue(r.Config.GlobalRequeueInterval.Duration), nil
		}
		mr.Status.Phase = v1alpha1.PhaseExecuting
		mr.Status.Message = fmt.Sprintf("retrying %d blocked node(s)", retried)
		setCondition(mr, v1alpha1.CondBlocked, metav1.ConditionFalse, "Retrying", mr.Status.Message)
		recomputeSummary(mr)
		if err := r.updateStatus(ctx, mr); err != nil {
			return ctrl.Result{}, err
		}
		return r.requeue(r.Config.EvictionPollInterval.Duration), nil
	}

	// Preflight-time block: re-validate in place. reconcileValidating keeps the
	// phase at Blocked while checks still fail (no Validating<->Blocked flicker,
	// no repeated audit records) and moves on when they pass.
	return r.reconcileValidating(ctx, mr, pol)
}

// resumePhase computes the phase a paused request resumes into.
//
// A request paused while a manual approval gate is still pending (its
// status.approvalGate is set) resumes back into AwaitingApproval, so the gate is
// re-evaluated rather than skipped. Without this, a request paused while waiting
// for Drain approval would resume straight into Planned -> Executing (which never
// re-checks the drain gate), letting a pause/resume cycle bypass the approval
// entirely.
func resumePhase(mr *v1alpha1.MaintenanceRequest) v1alpha1.Phase {
	switch {
	case mr.Status.ApprovalGate != "":
		return v1alpha1.PhaseAwaitingApproval
	case mr.Status.Plan != nil && len(mr.Status.Nodes) > 0:
		return v1alpha1.PhaseExecuting
	case mr.Status.Plan != nil:
		return v1alpha1.PhasePlanned
	default:
		return v1alpha1.PhaseValidating
	}
}

// nextPhaseAfterGate returns the phase to resume into once a gate clears.
func nextPhaseAfterGate(gate v1alpha1.Gate) v1alpha1.Phase {
	if gate == v1alpha1.GateUncordon {
		return v1alpha1.PhaseExecuting
	}
	return v1alpha1.PhasePlanned
}

// recordDecision audits a recorded approval decision.
func (r *MaintenanceRequestReconciler) recordDecision(mr *v1alpha1.MaintenanceRequest, decision *v1alpha1.GateDecision, action string) {
	if decision == nil {
		return
	}
	fields := map[string]string{"gate": string(decision.Gate), "decision": string(decision.Decision)}
	if decision.ApprovedBy != "" {
		fields["by"] = decision.ApprovedBy
	}
	if decision.Reason != "" {
		fields["reason"] = decision.Reason
	}
	r.audit.Record(mr, corev1.EventTypeNormal, action, fmt.Sprintf("%s gate %s", decision.Gate, decision.Decision), fields)
}

// planFields renders an ExecutionPlan as audit fields.
func planFields(plan *v1alpha1.ExecutionPlan) map[string]string {
	if plan == nil {
		return nil
	}
	return map[string]string{
		"strategy":      string(plan.Strategy),
		"totalNodes":    strconv.Itoa(int(plan.TotalNodes)),
		"batches":       strconv.Itoa(len(plan.Batches)),
		"maxConcurrent": strconv.Itoa(int(plan.MaxConcurrent)),
		"riskScore":     strconv.Itoa(int(plan.RiskScore)),
		"podsToEvict":   strconv.Itoa(int(plan.Impact.PodsToEvict)),
	}
}
