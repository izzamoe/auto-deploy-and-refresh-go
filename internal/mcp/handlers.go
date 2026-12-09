package mcp

import (
	"github.com/izzamoe/auto-deploy/internal/ops"
)

// NewHandlers returns the handler of every tool, by full name, for NewToolRegistry. The tools that
// change something are wrapped by Services.mutating (audit row, fail closed); the others only read.
func NewHandlers(s *Services) map[string]Handler {
	var deploy *ops.Deploy
	if s.Apps != nil && s.Queue != nil {
		deploy = ops.NewDeploy(s.Apps, s.Queue)
	}
	return map[string]Handler{
		"autodeploy_get_context":            s.getContext,
		"autodeploy_get_app_context":        s.getAppContext,
		"autodeploy_deploy_and_wait":        s.mutating("deploy_and_wait", s.deployAndWait(deploy)),
		"autodeploy_get_deploy":             s.getDeploy,
		"autodeploy_preflight":              s.preflight,
		"autodeploy_diagnose_failed_deploy": s.diagnose,
		"autodeploy_get_logs":               s.getLogs,
		"autodeploy_rollback_to":            s.mutating("rollback_to", s.rollbackTo),
		"autodeploy_set_config":             s.mutating("set_config", s.setConfig),
		"autodeploy_service":                s.mutating("service", s.service),
		"autodeploy_propose":                s.mutating("propose", s.propose),
		"autodeploy_get_proposal":           s.getProposal,
		"autodeploy_execute_proposal":       s.mutating("execute_proposal", s.executeProposal),
		"autodeploy_plan_manifest":          s.planManifest,
		"autodeploy_apply_manifest":         s.mutating("apply_manifest", s.applyManifest),
		"autodeploy_list_audit":             s.listAudit,
		"autodeploy_submit_feedback":        s.mutating("submit_feedback", s.submitFeedback),
	}
}
