package app

import (
	"context"
	"crypto/rand"
	"time"

	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type (
	userProfileDocument   = reading.ProfileDocument
	userProfile           = reading.Profile
	userProfilesDirectory = reading.ProfileDirectory
	userProfilesState     = reading.ProfilesState
)

var (
	userProfileIcon        = kitui.HomeSVG(`<circle cx="12" cy="8" r="4"/><path d="M4 21v-2a8 8 0 0 1 16 0v2"/>`)
	profileReadingMarkdown = reading.UnwrapExportEnvelope
)

func (a *App) selectedUserProfile() (userProfile, bool) { return a.userProfiles.SelectedProfile() }
func profileController(control ProjectControlClient) (reading.ProfilesController, error) {
	client, err := newAppAPIClient(control)
	return reading.ProfilesController{Client: client}, err
}
func (a *App) handleProfileAuthError(err error) {
	if reading.Status(err, 401, 403) || settings.IsControlAuthDenied(err) {
		appShellAdapter{a}.InvalidateReading()
	}
}

func (a *App) refreshUserProfiles() {
	s := &a.userProfiles
	control, ok := a.accessClient()
	if s.Loading || !ok || a.Update == nil {
		return
	}
	s.Loading, s.Next = true, time.Now().Add(4*time.Second)
	cancelPaneCtx(&s.RefreshCancel)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	s.RefreshCancel = cancel
	authEpoch := a.authEpoch
	go func() {
		defer cancel()
		var result userProfilesDirectory
		controller, err := profileController(control)
		if err == nil {
			result, err = controller.List(ctx)
		}
		a.Update(func() {
			s.Loading = false
			if authEpoch != a.authEpoch {
				return
			}
			s.RefreshCancel = nil
			if err != nil {
				a.handleProfileAuthError(err)
				s.Message = "用户画像暂时无法加载，请刷新重试"
				return
			}
			normalizeProfileSourceNames(&result)
			s.Loaded, s.Gateway, s.Directory = true, true, result
			if p, ok := a.selectedUserProfile(); ok && p.Status == "ready" && s.Message == "结果已接收，正在保存" {
				s.Message = ""
			}
			if _, ok := a.selectedUserProfile(); !ok {
				s.Selected = ""
				if len(result.Profiles) > 0 {
					s.Selected = result.Profiles[0].ID
				}
			}
			a.readUserProfile()
		})
	}()
}

func (a *App) selectUserProfile(id string) {
	if a.userProfiles.Select(id) {
		a.readUserProfile()
	}
}

func (a *App) readUserProfile() {
	s := &a.userProfiles
	p, ok := a.selectedUserProfile()
	if !ok || p.Document == nil {
		s.ClearBody()
		return
	}
	key := p.ID + "/" + p.Document.Dataset + "/" + p.Document.ID
	if s.BodyKey != "" && (s.BodyKey != key || (p.ContentVersion != "" && s.BodyVersion != p.ContentVersion)) {
		s.ClearBody()
	}
	control, hasControl := a.accessClient()
	if (key == s.BodyKey && time.Since(s.ReadAt) < 30*time.Second) || s.Reading || !hasControl || a.Update == nil {
		return
	}
	s.ReadGeneration++
	gen, selected, authEpoch := s.ReadGeneration, p.ID, a.authEpoch
	s.Reading = true
	cancelPaneCtx(&s.ReadCancel)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	s.ReadCancel = cancel
	go func() {
		defer cancel()
		var body string
		var profile userProfile
		controller, err := profileController(control)
		if err == nil {
			profile, body, err = controller.Get(ctx, selected)
		}
		a.Update(func() {
			if gen != s.ReadGeneration || selected != s.Selected || authEpoch != a.authEpoch {
				return
			}
			s.ReadCancel, s.Reading = nil, false
			current, exists := a.selectedUserProfile()
			if !exists || current.Document == nil || *current.Document != *p.Document || current.ContentVersion != p.ContentVersion {
				a.readUserProfile()
				return
			}
			if err != nil {
				a.handleProfileAuthError(err)
				if readingUnavailable(err) {
					s.ClearBody()
				}
				s.Message = "画像文档暂不可读，请刷新后核对"
				return
			}
			var doc userProfileDocument
			if profile.Document != nil {
				doc = *profile.Document
			}
			if doc != *p.Document || (p.ContentVersion != "" && profile.ContentVersion != p.ContentVersion) {
				s.ClearBody()
				s.Message = "画像文档已变更，请刷新后核对"
				return
			}
			s.Body, s.BodyKey, s.BodyVersion, s.ReadAt = body, key, profile.ContentVersion, time.Now()
		})
	}()
}

func (a *App) userProfileAction(p userProfile, action, body string) {
	s := &a.userProfiles
	control, ok := a.accessClient()
	if s.Busy || !ok || a.Update == nil || (p.Status == "saving" && (action == "cancel" || action == "delete")) {
		return
	}
	if action == "reconcile" {
		a.refreshUserProfiles()
		return
	}
	operation, authEpoch := "ui-"+rand.Text(), a.authEpoch
	s.Busy, s.Message = true, ""
	if action == "generate" || action == "import" {
		hc := newHTTPClient(control.HTTP, 0)
		hc.Timeout = 0
		control.HTTP = hc
	}
	go func() {
		controller, err := profileController(control)
		if err == nil {
			err = controller.Act(context.Background(), p, action, operation, body)
		}
		a.Update(func() {
			s.Busy = false
			if authEpoch != a.authEpoch {
				return
			}
			if err != nil {
				a.handleProfileAuthError(err)
				s.Message = "操作未确认，正在核对结果"
			} else if action == "import" {
				s.Open = false
			} else if action == "delete" {
				a.clearUserProfileBody("", "")
			}
			a.refreshUserProfiles()
		})
	}()
}

func (a *App) beginProfileImport(p userProfile) {
	s := &a.userProfiles
	if s.Drafts == nil {
		s.Drafts = map[string]string{}
	}
	s.DraftSource, s.Draft, s.Open = p.ID, s.Drafts[p.ID], true
}

// profileDisplayName 返回用户画像来源的用户可见展示名：编码 Agent 走全仓统一展示名，
// 「其他 AI」（manual）保持网关给出的名称。
func profileDisplayName(p userProfile) string {
	if p.Kind == "manual" {
		return p.Name
	}
	if _, ok := settings.AgentKindFromName(p.Kind); ok {
		return settings.AgentLabel(p.Kind)
	}
	if _, ok := settings.AgentKindFromName(p.Name); ok {
		return settings.AgentLabel(p.Name)
	}
	return p.Name
}

// normalizeProfileSourceNames 把用户画像来源名收敛为全仓统一的 Agent 展示名
// （网关返回的历史名称如 TraeX / TRAE IDE 会变成 TRAE CLI / TRAE CN）。
func normalizeProfileSourceNames(dir *userProfilesDirectory) {
	for i := range dir.Profiles {
		dir.Profiles[i].Name = profileDisplayName(dir.Profiles[i])
	}
}
