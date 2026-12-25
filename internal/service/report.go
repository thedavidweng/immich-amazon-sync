package service

import (
	"context"
)

// StatusReport is the canonical local status for every selected account. It
// reads only the durable ledger, never contacts either remote and never
// returns secrets, so the CLI, the dashboard, the JSON status endpoint and the
// metrics endpoint all agree for the same state.
func (s *Service) StatusReport(ctx context.Context, id string) (Report, error) {
	cfg, accounts, version, err := s.selectAccounts(id)
	if err != nil {
		return Report{}, err
	}
	report := Report{Accounts: make([]AccountResult, len(accounts))}
	for i, account := range accounts {
		engine, state, engineErr := s.localEngine(cfg, account, version)
		result := AccountResult{Account: state.hash, Code: "ok"}
		if engineErr != nil {
			result.Code = Code(engineErr)
			report.Accounts[i] = result
			continue
		}
		status, statusErr := engine.Status(ctx)
		result.Status = status
		if statusErr != nil {
			result.Code = Code(statusErr)
		}
		report.Accounts[i] = result
	}
	return report, nil
}
