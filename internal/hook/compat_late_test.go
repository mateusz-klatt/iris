//go:build compat

package hook

import (
	"context"
	"testing"

	"github.com/mateusz-klatt/iris/internal/compattest"
)

// compattest cannot import this package, so it repeats the limits and what a hook logs at each of them.
func TestCompatLateHooksAreJudgedByThisPackagesLimits(t *testing.T) {
	if compattest.HookDeadline != DefaultDeadline || compattest.RequestLimit != ReconcileDeadline {
		t.Errorf("limits = %v and %v, want %v and %v",
			compattest.HookDeadline, compattest.RequestLimit, DefaultDeadline, ReconcileDeadline)
	}
	for _, text := range []string{failureText(context.DeadlineExceeded), shellOverBudget, failureText(failSessionsLock)} {
		if !(compattest.HookRun{Logged: []string{text}}).Late(false) {
			t.Errorf("%q in a hook's log does not make it late", text)
		}
	}
}
