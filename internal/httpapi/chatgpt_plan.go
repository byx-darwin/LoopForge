package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"

	"agentflow/internal/chatgptplan"
	"agentflow/internal/domain"

	"github.com/gin-gonic/gin"
)

type chatGPTPlanHandlers struct {
	*deps
	service *chatgptplan.Service
}

func (h *chatGPTPlanHandlers) browser(c *gin.Context, mutation bool) (int64, string, bool) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	user, ok := h.requestUser(c.Request, false)
	cookie, err := c.Request.Cookie(authCookieName)
	if !ok || err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "请先登录 LoopForge"})
		return 0, "", false
	}
	origin := "http://" + c.Request.Host
	if h.service == nil || h.service.Origin() != origin || (mutation && c.GetHeader("Origin") != origin) {
		c.JSON(http.StatusForbidden, gin.H{"error": "请从 127.0.0.1 打开本地 LoopForge 使用 ChatGPT 授权"})
		return 0, "", false
	}
	digest := sha256.Sum256([]byte(cookie.Value))
	return user.ID, hex.EncodeToString(digest[:]), true
}

func (h *chatGPTPlanHandlers) status(c *gin.Context) {
	if h.service == nil || h.service.Origin() != "http://"+c.Request.Host {
		c.JSON(http.StatusOK, gin.H{"enabled": false})
		return
	}
	owner, _, ok := h.browser(c, false)
	if !ok {
		return
	}
	status, err := h.service.Status(owner)
	if err != nil {
		chatGPTPlanError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"enabled": true, "status": status})
}

func (h *chatGPTPlanHandlers) start(c *gin.Context) {
	owner, session, ok := h.browser(c, true)
	if !ok {
		return
	}
	target, err := h.service.Begin(c.Request.Context(), owner, session)
	if err != nil {
		chatGPTPlanError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"authorizeUrl": target})
}

func (h *chatGPTPlanHandlers) callback(c *gin.Context) {
	owner, session, ok := h.browser(c, false)
	if !ok {
		return
	}
	err := h.service.Connect(c.Request.Context(), owner, session, c.Request.URL.Query())
	if err != nil {
		message := "无法连接 ChatGPT 订阅，请返回个人配置重试。"
		if errors.Is(err, chatgptplan.ErrDenied) {
			message = "未授予 ChatGPT 订阅使用权限。"
		}
		c.Data(http.StatusBadRequest, "text/html; charset=utf-8", []byte("<!doctype html><html lang=zh-CN><meta charset=utf-8><title>ChatGPT 订阅</title><p>"+message+"</p><a href='/#/settings'>返回 LoopForge</a></html>"))
		return
	}
	c.Redirect(http.StatusSeeOther, "/#/settings")
}

func (h *chatGPTPlanHandlers) selectMode(c *gin.Context) {
	owner, _, ok := h.browser(c, true)
	if !ok {
		return
	}
	var input struct {
		Mode string `json:"mode"`
	}
	if !decode(c, &input) {
		return
	}
	if err := h.service.Select(c.Request.Context(), owner, input.Mode); err != nil {
		chatGPTPlanError(c, err)
		return
	}
	h.status(c)
}

func (h *chatGPTPlanHandlers) disconnect(c *gin.Context) {
	owner, _, ok := h.browser(c, true)
	if !ok {
		return
	}
	if err := h.service.Disconnect(c.Request.Context(), owner); err != nil {
		chatGPTPlanError(c, err)
		return
	}
	h.status(c)
}

func chatGPTPlanError(c *gin.Context, err error) {
	for _, known := range []error{chatgptplan.ErrCallback, chatgptplan.ErrDenied, chatgptplan.ErrReconnect, chatgptplan.ErrMode} {
		if errors.Is(err, known) {
			c.JSON(http.StatusBadRequest, gin.H{"error": known.Error()})
			return
		}
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": chatgptplan.ErrUnavailable.Error()})
}

// bindAssistantChatGPTPlan is used only for an explicitly bound platform turn.
// An expired selected grant stops the turn before it can use an API key.
func bindAssistantChatGPTPlan(c *gin.Context, service *chatgptplan.Service, user *domain.User, target *domain.AssistantExecutionTarget, engine string, model *string) bool {
	if service == nil || engine != assistantEngineCodex || target == nil || target.Pool != domain.ExecutionModeCloud || target.RunnerID != "" {
		return true
	}
	status, err := service.Status(user.ID)
	if err != nil {
		chatGPTPlanError(c, err)
		return false
	}
	if status.Mode != chatgptplan.ModePlan {
		return true
	}
	models, err := service.Models(c.Request.Context(), user.ID)
	if err != nil {
		chatGPTPlanError(c, err)
		return false
	}
	if len(models) == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "这项 ChatGPT 订阅当前没有可用的 Codex 模型"})
		return false
	}
	_, selected := assistantModelEngine(*model)
	if selected == "" || selected == "default" {
		*model = "codex:" + models[0].ID
	} else if !slices.ContainsFunc(models, func(m domain.CLIModel) bool { return m.ID == selected }) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "当前 ChatGPT 账号未开放所选模型"})
		return false
	}
	access, err := service.AccessToken(c.Request.Context(), user.ID)
	if err != nil {
		chatGPTPlanError(c, err)
		return false
	}
	user.CodexPlanAccessToken, user.CodexModels = access, models
	return true
}
