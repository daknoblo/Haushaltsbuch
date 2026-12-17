package web

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/daknoblo/Haushaltsbuch/internal/bankimport"
)

// ImportAISettingsVM separates global inference configuration from import data.
type ImportAISettingsVM struct {
	Environment []bankimport.EnvironmentVariable
	Enabled     bool
	Deployment  string
	Deployments []bankimport.Choice
	Unsupported []bankimport.UnsupportedDeployment
	Warnings    []string
	Error       string
}

// SelectedAvailable keeps a missing deployment visible instead of selecting another.
func (v ImportAISettingsVM) SelectedAvailable() bool {
	return slices.ContainsFunc(v.Deployments, func(c bankimport.Choice) bool { return c.Key() == v.Deployment })
}

func (s *Server) importAISettings(r *http.Request) (ImportAISettingsVM, error) {
	vm := ImportAISettingsVM{Enabled: s.bankAI != nil, Environment: (bankimport.Identity{}).Environment()}
	var err error
	if vm.Deployment, err = s.store.AIDeployment(r.Context()); err != nil {
		return vm, err
	}
	if s.bankAI != nil {
		vm.Environment = s.bankAI.Environment()
		vm.Deployments, err = s.bankAI.Deployments(r.Context())
		if err != nil {
			s.logger.Warn("bank import deployment discovery failed")
			vm.Error = T(r.Context(), "import.aiError")
		} else {
			vm.Unsupported = s.bankAI.Unsupported()
			vm.Warnings = s.discoveryWarnings(r.Context())
			if choice, ok := s.bankAI.Select(vm.Deployment); ok && vm.Deployment != "" && vm.Deployment != choice.Key() {
				// A selection saved before account-aware discovery is pinned to its account.
				if err := s.store.SetAIDeployment(r.Context(), choice.Key()); err != nil {
					return vm, err
				}
				vm.Deployment = choice.Key()
			}
		}
		if err == nil && len(vm.Deployments) == 0 {
			vm.Error = T(r.Context(), "settings.aiNoDeployments")
		}
	}
	return vm, nil
}

func (s *Server) handleImportAISettings(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	deployment := strings.TrimSpace(r.FormValue("deployment"))
	if deployment != "" {
		if s.bankAI == nil {
			s.clientError(w, r, http.StatusServiceUnavailable, "import.disabled")
			return
		}
		if _, err := s.bankAI.Deployments(r.Context()); err != nil {
			s.bankError(w, r, err)
			return
		}
		choice, ok := s.bankAI.Select(deployment)
		if !ok {
			parsed := bankimport.ParseChoice(deployment)
			for _, u := range s.bankAI.Unsupported() {
				if u.Name == parsed.Name && (parsed.Account == "" || strings.EqualFold(u.Account, parsed.Account)) {
					s.logger.Warn("bank import deployment rejected", "account", u.Account, "deployment", u.Name, "model", u.Model, "reason", string(u.Reason))
				}
			}
			s.bankError(w, r, bankimport.ErrDeployment)
			return
		}
		deployment = choice.Key()
	}
	if err := s.store.SetAIDeployment(r.Context(), deployment); err != nil {
		s.bankError(w, r, err)
		return
	}
	hxChanged(w)
}

func (s *Server) handleBankAccounts(w http.ResponseWriter, r *http.Request) {
	active, ok := s.requireActiveHousehold(w, r)
	if !ok {
		return
	}
	members, err := s.store.ListMembers(r.Context(), active)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	accounts, err := s.store.ListBankAccounts(r.Context(), active)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, bankAccountSettings(active, members, accounts))
}

func (s *Server) handleBankAccountRename(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	active, ok := s.importHousehold(w, r)
	if !ok {
		return
	}
	if err := s.store.RenameBankAccount(r.Context(), active, parseID(r.PathValue("id")), r.FormValue("name")); err != nil {
		s.bankError(w, r, err)
		return
	}
	hxChanged(w)
}

func (s *Server) handleBankAccountDefault(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	active, ok := s.importHousehold(w, r)
	if !ok {
		return
	}
	if err := s.store.SetDefaultBankAccount(r.Context(), active, parseID(r.PathValue("id"))); err != nil {
		s.bankError(w, r, err)
		return
	}
	http.Redirect(w, r, "/settings#bank-accounts", http.StatusSeeOther)
}

// Keep the bank-account panel in sync without replacing an in-flight member input.
func memberSettingsChanged(w http.ResponseWriter) {
	w.Header().Set("HX-Trigger", "hb:changed, hb:members-changed")
}

func (s *Server) discoveryWarnings(ctx context.Context) []string {
	var out []string
	for _, w := range s.bankAI.Warnings() {
		s.logger.Warn("bank import discovery incomplete", "reason", string(w.Code), "account", w.Account)
		switch w.Code {
		case bankimport.WarningGroupDenied:
			out = append(out, T(ctx, "settings.aiWarn.groupdenied"))
		case bankimport.WarningAccount:
			out = append(out, Tf(ctx, "settings.aiWarn.account", w.Account))
		default:
			out = append(out, T(ctx, "settings.aiWarn.group"))
		}
	}
	return out
}

func deploymentReason(ctx context.Context, r bankimport.Reason) string {
	switch r {
	case bankimport.ReasonState:
		return T(ctx, "settings.aiReason.state")
	case bankimport.ReasonFormat:
		return T(ctx, "settings.aiReason.format")
	case bankimport.ReasonBatch:
		return T(ctx, "settings.aiReason.batch")
	case bankimport.ReasonResponses:
		return T(ctx, "settings.aiReason.responses")
	case bankimport.ReasonNotChat:
		return T(ctx, "settings.aiReason.notchat")
	case bankimport.ReasonChatOff:
		return T(ctx, "settings.aiReason.chatoff")
	}
	return T(ctx, "settings.aiReason.unknown")
}
