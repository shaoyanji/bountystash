package decision

import "github.com/shaoyanji/bountystash/internal/decision/workflow"

func validTenant(s string) bool { return workflow.ValidID(s) }
