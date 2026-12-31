package server

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// monthStart returns the start of the current calendar month in UTC.
func monthStart(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// budgetFor returns the tenant's monthly budget: its own workspace's, else the
// operator workspace's (applied to each tenant separately, not pooled). 0
// means none.
func (s *Server) budgetFor(tenant string) float64 {
	if tenant == "" {
		tenant = defaultTenant
	}
	b := s.Governance.Workspace().MonthlyBudgetUSD
	if ws, ok := s.Governance.WorkspaceByID(tenant); ok && ws.ID == tenant && ws.MonthlyBudgetUSD != nil {
		b = ws.MonthlyBudgetUSD
	}
	if b == nil {
		return 0
	}
	return *b
}

// budgetError reports whether the tenant has spent its monthly budget.
//
// Spend is known only once a run finishes, so the check admits new work while
// the budget is not yet reached; runs already in flight can take spend past
// it. With Postgres persistence the total covers every replica (cached for a
// few seconds); with file or no persistence each replica counts only the
// usage it holds, so N replicas can together spend up to N times the budget.
func (s *Server) budgetError(tenant string) error { return s.budgetErrorWith(tenant, 0) }

// budgetErrorWith is budgetError with costs that aren't recorded yet.
func (s *Server) budgetErrorWith(tenant string, more float64) error {
	budget := s.budgetFor(tenant)
	if budget <= 0 {
		return nil
	}
	spent := s.Governance.CostSince(tenant, monthStart(time.Now())) + more
	if spent < budget {
		return nil
	}
	return fmt.Errorf("monthly budget of $%.2f reached ($%.2f spent this month); an admin can raise monthlyBudgetUsd on the workspace", budget, spent)
}

// allowBudget writes a 402 and returns false when the tenant's budget is spent, or its
// organization has used what it may this month on the kinds of clusters the runs are for.
func (s *Server) allowBudget(w http.ResponseWriter, tenant string, clusters ...string) bool {
	if err := s.budgetError(tenant); err != nil {
		writeJSON(w, http.StatusPaymentRequired, map[string]any{"error": err.Error(), "code": codeBudgetReached, "scope": scopeWorkspace})
		return false
	}
	for _, cluster := range clusters {
		if err := s.usageLimitError(tenant, cluster); errors.Is(err, errOwnerDeleted) {
			writeErr(w, http.StatusPaymentRequired, err.Error())
			return false
		} else if err != nil {
			writeLimitErr(w, http.StatusPaymentRequired, err)
			return false
		}
	}
	return true
}

// handleSpend serves GET /v1/spend: the selected workspace's monthly budget
// and its estimated spend this month, as the budget check counts it.
func (s *Server) handleSpend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	_, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	if tenant == "" || tenant == s.Governance.Workspace().ID {
		tenant = defaultTenant
	}
	start := monthStart(time.Now())
	writeJSON(w, http.StatusOK, map[string]any{
		"tenantId":          tenant,
		"monthStart":        start,
		"monthlyBudgetUsd":  s.budgetFor(tenant),
		"spentThisMonthUsd": s.Governance.CostSince(tenant, start),
	})
}
