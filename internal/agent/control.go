package agent

import (
	"context"
	"errors"
	"log"
	"strings"

	"netlab/internal/scenario"
	"netlab/internal/transaction"
)

func manualMutation(method string) bool {
	switch method {
	case "tc_revision", "tc_active", "tc_history", "tc_status", "tc_operation",
		"ingress_active", "ingress_owned", "ingress_operation", "ingress_local_status",
		"duplex_active", "duplex_owned", "duplex_operation", "duplex_local_status",
		"bridge_active", "bridge_owned", "bridge_operation", "bridge_local_status", "step_local_status_all":
		return false
	default:
		return true
	}
}
func controlRequestWithGate(ctx context.Context, m *transaction.Manager, r Request, gate *scenario.ControlGate) Response {
	if gate != nil && manualMutation(r.Method) {
		release, err := gate.EnterManual()
		if err != nil {
			return Response{Code: "REVISION_CONFLICT", Error: "scenario reservation active"}
		}
		defer release()
	}
	return controlRequest(ctx, m, r)
}

type ControlError struct {
	Code    string
	Message string
}

func (e *ControlError) Error() string { return e.Message }

func publicStepOperation(tx *transaction.StepTransaction) *StepOperation {
	if tx == nil {
		return nil
	}
	return &StepOperation{ID: tx.ID, PlanID: tx.PlanID, Status: tx.Status, Deadline: tx.Deadline, User: tx.User, Target: tx.Target, Desired: tx.Desired, Kind: tx.Kind, SecondaryTarget: tx.SecondaryTarget, SecondaryDesired: tx.SecondaryDesired, UpdateOf: tx.UpdateOf, DisabledDirection: tx.DisabledDirection, EnableDirection: tx.EnableDirection, PromotionDesired: tx.PromotionDesired, SharedLegacy: tx.SharedLegacy}
}

func controlRequest(ctx context.Context, m *transaction.Manager, r Request) Response {
	if m == nil {
		return Response{Code: "CONTROL_DISABLED", Error: "traffic control is disabled"}
	}
	if r.User == "" || len(r.User) > 64 || (r.PreviousBootID != "" && r.Method != "tc_local_forget_after_reboot") {
		return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
	}
	var result Response
	var err error
	switch r.Method {
	case "ingress_plan":
		if r.Target == "" || len(r.Target) > 256 || r.Revision == nil || r.Profile == nil || r.Disable || r.Preflight {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.StepPlan
		v, err = m.PlanIngress(ctx, r.User, r.Target, *r.Revision, *r.Profile)
		result.StepPlan = &v
	case "ingress_promote_plan":
		if r.Target == "" || len(r.Target) > 256 || r.Revision == nil || r.Profile == nil || r.SecondaryTarget != "" || r.SecondaryProfile != nil || r.Direction != "" || r.Disable || r.Preflight {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.StepPlan
		v, err = m.PlanIngressPromotion(ctx, r.User, r.Target, *r.Revision, *r.Profile)
		result.StepPlan = &v
	case "bridge_plan":
		if r.Target == "" || len(r.Target) > 256 || r.SecondaryTarget == "" || len(r.SecondaryTarget) > 256 || r.Target == r.SecondaryTarget || r.Revision == nil || r.Profile == nil || r.SecondaryProfile == nil || r.Disable || r.Preflight {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.StepPlan
		v, err = m.PlanBridge(ctx, r.User, r.Target, r.SecondaryTarget, *r.Revision, *r.Profile, *r.SecondaryProfile)
		result.StepPlan = &v
	case "duplex_plan":
		if r.Target == "" || len(r.Target) > 256 || r.SecondaryTarget != "" || r.Revision == nil || r.Profile == nil || r.SecondaryProfile == nil || r.Disable || r.Preflight {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.StepPlan
		v, err = m.PlanDuplex(ctx, r.User, r.Target, *r.Revision, *r.Profile, *r.SecondaryProfile)
		result.StepPlan = &v
	case "duplex_disable_plan":
		if r.Target == "" || len(r.Target) > 256 || r.Revision == nil || (r.Direction != "ingress" && r.Direction != "egress") || r.SecondaryTarget != "" || r.Profile != nil || r.SecondaryProfile != nil || r.Disable || r.Preflight {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.StepPlan
		v, err = m.PlanDuplexDisable(ctx, r.User, r.Target, r.Direction, *r.Revision)
		result.StepPlan = &v
	case "duplex_enable_plan":
		if r.Target == "" || len(r.Target) > 256 || r.Revision == nil || (r.Direction != "ingress" && r.Direction != "egress") || r.SecondaryTarget != "" || r.Profile != nil || r.SecondaryProfile != nil || r.Disable || r.Preflight {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.StepPlan
		v, err = m.PlanDuplexEnable(ctx, r.User, r.Target, r.Direction, *r.Revision)
		result.StepPlan = &v
	case "ingress_apply", "bridge_apply", "duplex_apply":
		if r.PlanID == "" || r.IdempotencyKey == "" {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.StepTransaction
		kind := stepMethodKind(r.Method)
		v, err = m.ApplyStepsKind(ctx, r.User, r.PlanID, r.IdempotencyKey, kind)
		result.StepOperation = publicStepOperation(&v)
	case "ingress_confirm", "ingress_rollback", "ingress_restore", "ingress_operation", "bridge_confirm", "bridge_rollback", "bridge_restore", "bridge_operation", "duplex_confirm", "duplex_rollback", "duplex_restore", "duplex_operation":
		if r.OperationID == "" {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.StepTransaction
		kind := stepMethodKind(r.Method)
		switch r.Method {
		case "ingress_confirm", "bridge_confirm", "duplex_confirm":
			v, err = m.ConfirmStepsKind(ctx, r.User, r.OperationID, kind)
		case "ingress_rollback", "bridge_rollback", "duplex_rollback":
			v, err = m.RollbackStepOperationKind(ctx, r.User, r.OperationID, kind)
		case "ingress_restore", "bridge_restore", "duplex_restore":
			v, err = m.RestoreOwnedStepsKind(ctx, r.User, r.OperationID, kind)
		case "ingress_operation", "bridge_operation", "duplex_operation":
			v, err = m.StepOperationKind(r.User, r.OperationID, kind)
		}
		result.StepOperation = publicStepOperation(&v)
	case "ingress_active", "bridge_active", "duplex_active":
		kind := stepMethodKind(r.Method)
		result.StepOperation = publicStepOperation(m.ActiveStepKind(r.User, kind))
	case "ingress_owned", "bridge_owned", "duplex_owned":
		if r.Target == "" || len(r.Target) > 256 {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		kind := stepMethodKind(r.Method)
		result.StepOperation = publicStepOperation(m.OwnedStepKind(r.User, r.Target, kind))
	case "ingress_local_status", "bridge_local_status", "duplex_local_status":
		kind := stepMethodKind(r.Method)
		result.StepOperation = publicStepOperation(m.LocalStepStatusKind(kind))
	case "step_local_status_all":
		for _, tx := range m.LocalStepStatuses() {
			result.StepOperations = append(result.StepOperations, *publicStepOperation(&tx))
		}
	case "ingress_local_restore", "bridge_local_restore", "duplex_local_restore":
		if r.OperationID == "" {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		log.Printf("local %s requested by dedicated web account", r.Method)
		var v transaction.StepTransaction
		kind := stepMethodKind(r.Method)
		v, err = m.RestoreOwnedStepsLocalKind(ctx, r.OperationID, kind)
		result.StepOperation = publicStepOperation(&v)
	case "tc_revision":
		v, degraded := m.Summary()
		result.Revision = &v
		result.Degraded = &degraded
	case "tc_active":
		result.Operation = m.Active(r.User)
	case "tc_history":
		result.Operations = m.History()
	case "tc_status":
		if r.Target == "" || len(r.Target) > 256 {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.TargetState
		v, err = m.Target(ctx, r.Target)
		result.TargetState = &v
	case "tc_local_recover":
		log.Printf("local recovery requested by dedicated web account")
		result.Operation, err = m.RecoverLocal(ctx)
	case "tc_local_forget":
		if r.Target == "" || len(r.Target) > 256 {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		log.Printf("local ownership reconciliation requested for %s", r.Target)
		err = m.ForgetLocal(ctx, r.Target)
	case "tc_local_forget_after_reboot":
		if r.User != "local-operator" || r.Target == "" || len(r.Target) > 256 || len(r.PreviousBootID) > 36 {
			return Response{Code: "INVALID_REQUEST", Error: "invalid reboot reconciliation request"}
		}
		var degraded bool
		degraded, err = m.ForgetAfterReboot(ctx, r.Target, r.PreviousBootID)
		result.Degraded = &degraded
		if err == nil {
			log.Printf("local operator reconciled %s after OS reboot; degraded=%t", r.Target, degraded)
		}
	case "tc_plan":
		if r.Target == "" || len(r.Target) > 256 || r.Revision == nil || (r.Disable && r.Preflight) || ((r.Disable || r.Preflight) && r.Profile != nil) || (!r.Disable && !r.Preflight && r.Profile == nil) {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.Plan
		if r.Preflight {
			v, err = m.PlanPreflight(ctx, r.User, r.Target, *r.Revision)
		} else if r.Disable {
			v, err = m.PlanDisable(ctx, r.User, r.Target, *r.Revision)
		} else {
			v, err = m.Plan(ctx, r.User, r.Target, *r.Revision, *r.Profile)
		}
		result.Plan = &v
	case "tc_apply":
		if r.PlanID == "" || r.IdempotencyKey == "" {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.Operation
		v, err = m.Apply(ctx, r.User, r.PlanID, r.IdempotencyKey)
		result.Operation = &v
	case "tc_confirm":
		if r.OperationID == "" {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.Operation
		v, err = m.Confirm(r.User, r.OperationID)
		result.Operation = &v
	case "tc_rollback":
		if r.OperationID == "" {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.Operation
		v, err = m.Rollback(ctx, r.User, r.OperationID)
		result.Operation = &v
	case "tc_operation":
		if r.OperationID == "" {
			return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
		}
		var v transaction.Operation
		v, err = m.Operation(r.User, r.OperationID)
		result.Operation = &v
	default:
		return Response{Code: "INVALID_REQUEST", Error: "unsupported method"}
	}
	if err == nil {
		return result
	}
	log.Printf("traffic control %s: %v", r.Method, err)
	if result.Operation != nil && result.Operation.Status == "degraded" {
		result.Code = "DEGRADED"
		result.Error = "recovery is required"
		return result
	}
	if result.StepOperation != nil && result.StepOperation.Status == "degraded" {
		result.Code = "DEGRADED"
		result.Error = "recovery is required"
		return result
	}
	switch {
	case errors.Is(err, transaction.ErrProtected):
		result.Code = "TARGET_PROTECTED"
		result.Error = "target is protected"
	case errors.Is(err, transaction.ErrConflict):
		result.Code = "REVISION_CONFLICT"
		result.Error = "state or revision changed"
	case errors.Is(err, transaction.ErrExpired):
		result.Code = "EXPIRED"
		result.Error = "plan or confirmation expired"
	case errors.Is(err, transaction.ErrDegraded):
		result.Code = "DEGRADED"
		result.Error = "recovery is required"
	case errors.Is(err, transaction.ErrPreflight):
		result.Code = "PREFLIGHT_REQUIRED"
		result.Error = "physical restore preflight required"
	default:
		result.Code = "CONTROL_REJECTED"
		result.Error = "control request rejected"
	}
	return result
}

func stepMethodKind(method string) string {
	if strings.HasPrefix(method, "bridge_") {
		return "bridge"
	}
	if strings.HasPrefix(method, "duplex_") {
		return "duplex"
	}
	return ""
}
