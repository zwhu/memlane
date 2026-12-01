package settings

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"
)

var generationValidationPollInterval = 2 * time.Second

func generationValidationPath(operation string) string {
	return "/v1/generation/validations/" + url.PathEscape(operation)
}

func (c ProjectControlClient) readGenerationValidation(parent context.Context, operation string, out *GenerationValidation) error {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	return c.request(ctx, http.MethodGet, generationValidationPath(operation), nil, out)
}

var errGenerationValidationExitUnconfirmed = errors.New("尚未确认验证进程已退出")

func (c ProjectControlClient) stopGenerationValidation(operation string, revision int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var receipt struct {
		Result struct {
			Operation string `json:"operation_id"`
			Exited    bool   `json:"local_process_exited"`
		} `json:"result"`
	}
	payload := map[string]any{"expected_revision": revision, "operation_id": integrationOperation()}
	if err := c.request(ctx, http.MethodDelete, generationValidationPath(operation), payload, &receipt); err != nil {
		return err
	}
	if receipt.Result.Operation != operation || !receipt.Result.Exited {
		return errGenerationValidationExitUnconfirmed
	}
	return nil
}

func (a *Controller) pollGenerationValidation(operation string) {
	a.pollGenerationValidationWithTiming(operation, generationValidationPollInterval, 7*time.Minute)
}

func (a *Controller) pollGenerationValidationWithTiming(operation string, interval, budget time.Duration) {
	client, ok := a.accessClient()
	if !ok || operation == "" {
		return
	}
	if a.integrations.ValidationCancel != nil {
		a.integrations.ValidationCancel()
	}
	// The local provider has a 360s backend budget. Observe its terminal receipt
	// beyond that budget without cancelling or resubmitting the model operation.
	parent, stop := context.WithTimeout(context.Background(), budget)
	a.integrations.ValidationCancel = stop
	agentApply := a.integrations.GenerationAgentApply
	go func() {
		defer stop()
		defer func() {
			if errors.Is(parent.Err(), context.DeadlineExceeded) {
				a.dispatch(func() {
					s := &a.integrations
					if s.ValidationOperation == operation && generationValidationActive(s.Validation) {
						s.GenerationAgentApply = false
						s.Error = "等待验证回执超时，请核对原验证；不会重新发起验证。"
					}
				})
			}
		}()
		for {
			var receipt GenerationValidation
			err := client.readGenerationValidation(parent, operation, &receipt)
			if parent.Err() != nil {
				return
			}
			var refreshed *GenerationDirectory
			if agentApply && err == nil && receipt.Status == "passed" {
				ctx, cancel := context.WithTimeout(parent, 15*time.Second)
				var directory GenerationDirectory
				if client.request(ctx, "GET", "/v1/generation", nil, &directory) == nil {
					refreshed = &directory
				}
				cancel()
			}
			terminal := err != nil || !generationValidationActive(receipt)
			a.dispatch(func() {
				if a.integrations.ValidationOperation != operation {
					return
				}
				if terminal {
					a.integrations.Message = ""
				}
				if err != nil {
					a.integrations.GenerationAgentApply = false
					var rejected *ControlResponseError
					if errors.As(err, &rejected) && rejected.Status == 404 {
						a.integrations.Validation = GenerationValidation{Status: "result_unknown", ErrorCode: "validation_not_recorded"}
						a.integrations.Error = "未找到该次验证记录，可能尚未成功提交，可点击「重新验证」重新发起。"
						if rejected.Code == "generation_validation_not_found" && a.finishGenerationOperation(operation) &&
							a.initialSetup && a.onboardingPage() == onboardingProcess {
							a.onboardingGeneration.phase = onboardingValidating
							a.onboardingGeneration.failure = "服务端未登记这次验证，可以重新验证或修改配置。"
						}
					} else {
						a.integrations.Error = "验证回执暂时不可用，请核对原验证"
					}
				} else {
					a.integrations.Validation = receipt
					if generationValidationCanFinish(receipt) && a.finishGenerationOperation(operation) {
						if refreshed != nil {
							a.integrations.Generation = *refreshed
						}
						a.finishAgentModelValidation(operation, receipt)
					} else if terminal {
						a.integrations.GenerationAgentApply = false
					}
				}
				if terminal && refreshed == nil {
					a.RefreshIntegrations()
				}
			})
			if terminal {
				return
			}
			select {
			case <-time.After(interval):
			case <-parent.Done():
				return
			}
		}
	}()
}

func (a *Controller) cancelGenerationValidation() {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.ValidationOperation == "" {
		return
	}
	s.GenerationAgentApply = false
	if s.ValidationCancel != nil {
		s.ValidationCancel()
		s.ValidationCancel = nil
	}
	s.Busy = true
	s.Error = ""
	operation := s.ValidationOperation
	revision := s.Generation.Revision
	go func() {
		err := client.stopGenerationValidation(operation, revision)
		a.dispatch(func() {
			s.Busy = false
			switch {
			case IsControlErrorCode(err, http.StatusNotFound, "generation_validation_not_found"):
				s.Validation = GenerationValidation{Status: "result_unknown", ErrorCode: "validation_not_recorded"}
				s.Message = ""
				s.Error = "未找到该次验证记录，可能尚未成功提交，可点击「重新验证」重新发起。"
				a.finishGenerationOperation(operation)
				a.RefreshIntegrations()
				return
			case errors.Is(err, errGenerationValidationExitUnconfirmed):
				s.Error = "尚未确认验证进程已退出，请核对原验证"
			case err != nil:
				s.Error = "停止验证的结果未确认，请核对原验证"
			default:
				s.Error = ""
				s.Message = "已请求停止验证；远端请求结果仍以回执为准"
				s.MessageScope = "generation"
			}
			a.pollGenerationValidation(operation)
		})
	}()
}
