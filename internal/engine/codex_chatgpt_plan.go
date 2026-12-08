package engine

import (
	"context"
	"errors"
	"slices"
	"strings"

	"agentflow/internal/chatgptplan"
	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

func (e *Engine) bindLoopChatGPTPlan(ctx context.Context, owner int64, ex domain.ExecutorDefinition, options runtime.InvocationOptions) (domain.ExecutorDefinition, runtime.InvocationOptions, error) {
	if e.ChatGPTPlan == nil {
		return ex, options, nil
	}
	status, err := e.ChatGPTPlan.Status(owner)
	if err != nil {
		return ex, options, err
	}
	if status.Mode != chatgptplan.ModePlan {
		return ex, options, nil
	}
	models, err := e.ChatGPTPlan.Models(ctx, owner)
	if err != nil {
		return ex, options, err
	}
	if len(models) == 0 {
		return ex, options, errors.New("这项 ChatGPT 订阅当前没有可用的 Codex 模型")
	}
	model := strings.TrimPrefix(ex.Model, "codex:")
	if model == "" || model == "default" {
		model = models[0].ID
	}
	if !slices.ContainsFunc(models, func(m domain.CLIModel) bool { return m.ID == model }) {
		return ex, options, errors.New("运行责任人的 ChatGPT 账号未开放所选 Codex 模型")
	}
	access, err := e.ChatGPTPlan.AccessToken(ctx, owner)
	if err != nil {
		return ex, options, err
	}
	options.CodexPlanAccessToken, options.CodexContextWindow = access, 0
	ex.Model = model
	return ex, options, nil
}
