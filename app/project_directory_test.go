package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestProjectDirectoryCatalog(t *testing.T) {
	t.Run("remove unrelated project preserves selected identity and reading", func(t *testing.T) {
		a := New(Config{ServiceURL: "http://127.0.0.1:18999"}, nil)
		first := syntheticAccessDirectory()
		first.Projects = append([]AccessProject{{ID: "removed", Dataset: "old-dataset"}}, first.Projects...)
		a.applyAccessDirectory(first)
		a.page, a.project = "知识", 1
		pane := a.state()
		pane.Loaded, pane.ListScroll.Y = true, 42
		pane.Selected = &Item{ID: "item", Dataset: "dataset", Body: "kept", BodyLoaded: true}
		next := syntheticAccessDirectory()
		next.Revision = 2
		a.applyAccessDirectory(next)
		require(t, !(len(a.Config.Projects) != 1 || a.Config.Projects[0].ID != "p" || a.project != 0 || a.state() != pane), "catalog removal changed selected identity", a.Config.Projects, a.project)
		require(t, !(pane.Selected == nil || pane.Selected.Body != "kept" || pane.ListScroll.Y != 42), "valid reading was lost")
		if rows := a.searchCatalog(""); len(rows) != 1 || rows[0].Dataset != "dataset" {
			t.Fatal("obsolete search scope", rows)
		}
	})
	t.Run("rebind withdraws old body", func(t *testing.T) {
		a := New(Config{ServiceURL: "http://127.0.0.1:18999"}, nil)
		a.applyAccessDirectory(syntheticAccessDirectory())
		a.page = "知识"
		pane := a.state()
		pane.Selected = &Item{ID: "old", Dataset: "dataset", Body: "must disappear", BodyLoaded: true}
		next := syntheticAccessDirectory()
		next.Revision = 2
		next.Projects[0].Dataset = "replacement"
		a.applyAccessDirectory(next)
		require(t, !(a.page != "总览" || pane.Selected != nil || a.Config.Projects[0].Dataset != "replacement"), "old association survived")
	})
	t.Run("registry alone supplies code and common associations", func(t *testing.T) {
		a := New(Config{ServiceURL: "http://127.0.0.1:18999", Projects: []Project{{ID: "p", Dataset: "dataset", CodeDataset: "stale-code", CodeEnabled: true}}, Common: []Project{{ID: "stale", Dataset: "stale-common"}}}, nil)
		a.applyAccessDirectory(syntheticAccessDirectory())
		require(t, !(len(a.Config.Common) != 0 || a.Config.Projects[0].CodeDataset != "" || a.Config.Projects[0].CodeEnabled), "local associations overrode registry")
	})
}

func TestAllProjectsSidebarClickRevealsRestorableHiddenCard(t *testing.T) {
	a := overviewFixture(t)
	a.Update = nil
	a.Config.Projects[0].Name = "hidden-first"
	p := a.Config.Projects[0]
	a.overviewState.AllProjects = false
	requireNoErr(t, a.setProjectHidden(p, true))
	tt := ui.NewTester(a.View, 1200, 820)
	requireNoErr(t, tt.Click(fmt.Sprintf("全部 %d", len(a.Config.Projects))))
	tt.Frame()
	label := "全部项目：" + p.Name
	box, found := tt.Find(label)
	requiref(t, !(!found || box.W <= 0 || box.H <= 0 || box.Y < 48 || box.Y+box.H > 820), "all click left the hidden project's recovery card outside the viewport: found=%v box=%+v scroll=%+v", found, box, a.overviewState.Scroll)
	fixtureImage(t, tt, "all-projects-modal-1200")
	requireNoErr(t, tt.RightClick(label))
	requireNoErr(t, tt.ChooseMenuItem("取消隐藏"))
	require(t, !(a.projectIsHidden(p)), "all-project entry did not restore the hidden project")
	require(t, a.allProjectsOpen, "restoring unexpectedly closed the project list")
	requireNoErr(t, tt.Click("关闭全部项目"))
	require(t, !(a.allProjectsOpen || a.page != "总览" || a.overviewState.Scroll.Y != 0), "closing all-projects changed the original page or scroll")
}

func TestAllProjectsOpenKeepsCurrentProjectAndReadingPosition(t *testing.T) {
	a, _, _ := projectVisibilityFixture(t)
	a.page, a.kind = "知识", "知识"
	s := a.state()
	s.Loaded, s.Knowledge.Initialized = true, true
	s.ListScroll.Y = 45
	tt := ui.NewTester(a.View, 1200, 820)
	page, project := a.page, a.project
	scroll := s.ListScroll.Y
	requireNoErr(t, tt.Click(fmt.Sprintf("全部 %d", len(a.Config.Projects))))
	require(t, !(!a.allProjectsOpen || a.page != page || a.project != project || s.ListScroll.Y != scroll), "opening all projects changed the current reading context")
	requireNoErr(t, tt.Click("关闭全部项目"))
	require(t, !(a.allProjectsOpen || a.page != page || a.project != project), "closing all projects changed the current project")
}

func TestAllProjectsDismissPreservesOverviewScroll(t *testing.T) {
	for _, method := range []string{"escape", "outside"} {
		t.Run(method, func(t *testing.T) {
			a := overviewFixture(t)
			a.Update = nil
			tt := ui.NewTester(a.View, 1200, 820)
			a.overviewState.Scroll.Y = 120
			tt.Frame()
			before := a.overviewState.Scroll.Y
			require(t, before > 0, "fixture has no real overview scroll position")
			requireNoErr(t, tt.Click(fmt.Sprintf("全部 %d", len(a.Config.Projects))))
			if method == "escape" {
				tt.Key(0, ui.KeyEscape)
			} else {
				tt.Press(20, 20)
				tt.Release(20, 20)
			}
			require(t, !(a.allProjectsOpen || a.page != "总览" || a.overviewState.Scroll.Y != before), "dismiss changed the original page or scroll")
		})
	}
}

func TestAllProjectsUsesCurrentIndexAfterDirectoryChanges(t *testing.T) {
	a := overviewFixture(t)
	a.Update = nil
	p := a.Config.Projects[2]
	tt := ui.NewTester(a.View, 1200, 820)
	requireNoErr(t, tt.Click(fmt.Sprintf("全部 %d", len(a.Config.Projects))))
	a.Config.Projects = a.Config.Projects[1:]
	tt.Frame()
	requireNoErr(t, tt.Click("打开项目："+p.Name))
	require(t, !(a.allProjectsOpen || a.project != 1 || a.Config.Projects[a.project].ID != p.ID), "project list used an obsolete index")
}

func TestProjectRenameUnknownConfirmationNeverWritesBindings(t *testing.T) {
	a := settingsFixture()
	directory := a.access.Directory
	var writes atomic.Int32
	var applied atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			writes.Add(1)
			var input map[string]any
			json.NewDecoder(r.Body).Decode(&input)
			check(t, !(r.URL.Path != "/api/projects/p/name" || len(input) != 2 || input["name"] != "新的名称" || input["expected_revision"] != float64(4)), "rename payload includes wrong target or bindings", input)
			w.WriteHeader(500)
			return
		}
		check(t, !(r.Method != "GET" || r.URL.Path != "/api/projects"), "unexpected request", r.Method, r.URL.Path)
		result := directory
		result.Projects = append([]AccessProject(nil), directory.Projects...)
		if applied.Load() {
			result.Projects[0].Name = "新的名称"
			result.Revision++
		}
		writeJSON(w, result)
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "control.token")
	os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600)
	a.Config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}
	updates := make(chan func(), 10)
	a.Update = func(fn func()) { updates <- fn }
	a.openProjectCreation("p")
	a.projectCreate.Name = "新的名称"
	// A stale local folder must never be submitted while editing.
	a.projectCreate.Folder = "/synthetic/do-not-link"
	a.submitProjectCreation()
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
	require(t, !(!a.projectCreate.Submitted || writes.Load() != 1), "unknown rename not locked")
	a.submitProjectCreation()
	a.confirmProjectCreation()
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
	require(t, !(!a.projectCreate.Open || !a.projectCreate.Submitted || writes.Load() != 1), "old name falsely confirmed or rename resent")
	applied.Store(true)
	a.confirmProjectCreation()
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
	require(t, !(a.projectCreate.Open || writes.Load() != 1 || a.Config.Projects[0].Name != "新的名称"), "GET confirmation failed")
	require(t, !(a.access.Directory.Projects[0].Dataset != "ds" || a.access.Directory.Projects[0].Aliases[0] != "/synthetic/memlane"), "rename changed bindings")
}

func TestProjectCreationSuggestionUsesOneExistingDataset(t *testing.T) {
	for _, kind := range []string{"dataset", "project"} {
		t.Run(kind, func(t *testing.T) {
			a := settingsFixture()
			var writes atomic.Int32
			directory := a.access.Directory
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					writes.Add(1)
					var input map[string]any
					json.NewDecoder(r.Body).Decode(&input)
					check(t, !(input["workspace"] != "/synthetic/new-project" || input["expected_revision"] != float64(4)), "wrong creation fields", input)
					check(t, !(kind == "dataset" && (r.URL.Path != "/api/projects" || input["dataset_id"] != "existing" || len(input) != 4)), "dataset suggestion duplicated", input)
					check(t, !(kind == "project" && (r.URL.Path != "/api/projects/existing/aliases" || len(input) != 2)), "project suggestion duplicated", input)
					project := AccessProject{ID: "existing", Name: "已有项目", Dataset: "existing", Aliases: []string{"/synthetic/new-project"}}
					directory.Projects = append(directory.Projects, project)
					directory.Revision++
					writeJSON(w, project)
					return
				}
				writeJSON(w, directory)
			}))
			defer server.Close()
			token := filepath.Join(t.TempDir(), "control.token")
			os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600)
			a.Config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}
			updates := make(chan func(), 10)
			a.Update = func(fn func()) { updates <- fn }
			a.projectCreate = projectCreateState{Open: true, Loaded: true, Name: "已有项目", Folder: "/synthetic/new-project", Selected: &projectSuggestion{ID: "existing", Name: "已有项目", Kind: kind}}
			a.submitProjectCreation()
			drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
			require(t, !(a.projectCreate.Open || writes.Load() != 1), "creation not confirmed", a.projectCreate.Message)
		})
	}
}

func TestExistingRecordsCanBeLinkedWithoutFolderAndCancelledWithoutWrites(t *testing.T) {
	a := settingsFixture()
	var writes atomic.Int32
	directory := a.access.Directory
	linked := AccessProject{ID: "linked", Name: "历史项目", Dataset: "existing", Aliases: []string{}, Status: "verified"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			writes.Add(1)
			var input map[string]any
			json.NewDecoder(r.Body).Decode(&input)
			check(t, !(r.URL.Path != "/api/projects" || len(input) != 3 || input["dataset_id"] != "existing" || input["name"] != "历史项目" || input["expected_revision"] != float64(4)), "association submitted a folder or wrong identity", input)
			directory.Projects = append(directory.Projects, linked)
			directory.Revision++
			writeJSON(w, linked)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/api/linkable-datasets" {
			writeJSON(w, []LinkableDataset{{ID: "existing", Name: "历史项目"}})
			return
		}
		if r.Method == "GET" && r.URL.Path == "/api/discovered-workspaces" {
			writeJSON(w, []DiscoveredWorkspace{})
			return
		}
		check(t, !(r.Method != "GET" || r.URL.Path != "/api/projects"), "unexpected request", r.Method, r.URL.Path)
		writeJSON(w, directory)
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "control.token")
	os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600)
	a.Config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}
	updates := make(chan func(), 30)
	a.Update = func(fn func()) { updates <- fn }
	a.projectCreate.Loaded = true
	a.projectCreate.Suggestions = []projectSuggestion{{ID: "existing", Name: "历史项目", Kind: "dataset"}}
	a.ChooseProjectFolder = func() (string, error) { return "/synthetic/old-draft", nil }
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "新建项目")
	clickProjectUI(t, tt, "添加文件夹")
	clickProjectUI(t, tt, "建议关联：历史项目")
	require(t, !(tt.HasText("源文件夹") || tt.HasText("添加文件夹") || a.projectCreate.Folder != ""), "existing records still require or retain a folder")
	clickProjectUI(t, tt, "取消选择")
	require(t, !(a.projectCreate.Selected != nil || !tt.HasText("源文件夹")), "cancel selection did not restore new-project form")
	clickProjectUI(t, tt, "建议关联：历史项目")
	clickProjectUI(t, tt, "取消")
	require(t, !(a.projectCreate.Open || writes.Load() != 0), "cancel wrote association")
	clickProjectUI(t, tt, "新建项目")
	clickProjectUI(t, tt, "关联项目")
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
	require(t, !(a.projectCreate.Open || writes.Load() != 1 || a.Config.Projects[a.project].ID != "linked"), "folderless association did not complete", a.projectCreate.Message)
}

func TestFolderlessAssociationUnknownReceiptCanBeConfirmedWithoutResubmit(t *testing.T) {
	a := settingsFixture()
	var writes atomic.Int32
	directory := a.access.Directory
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			writes.Add(1)
			directory.Projects = append(directory.Projects, AccessProject{ID: "linked", Name: "历史项目", Dataset: "existing"})
			directory.Revision++
			w.WriteHeader(500)
			return
		}
		writeJSON(w, directory)
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "control.token")
	os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600)
	a.Config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}
	updates := make(chan func(), 10)
	a.Update = func(fn func()) { updates <- fn }
	a.projectCreate = projectCreateState{Open: true, Loaded: true, Name: "历史项目", Selected: &projectSuggestion{ID: "existing", Name: "历史项目", Kind: "dataset"}}
	a.submitProjectCreation()
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
	require(t, a.projectCreate.Submitted, "unknown receipt was cleared")
	a.confirmProjectCreation()
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
	require(t, !(a.projectCreate.Open || writes.Load() != 1), "confirmation missed folderless project or repeated write")
}

func TestProjectCreateConflictUnlocksFormByHTTPStatus(t *testing.T) {
	for _, code := range []string{"revision_conflict", "project_workspace_conflict"} {
		t.Run(code, func(t *testing.T) {
			a := settingsFixture()
			var reads, writes atomic.Int32
			transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					writes.Add(1)
					w.WriteHeader(http.StatusConflict)
					writeJSON(w, map[string]string{"error": code, "phase": "pre_mutation"})
					return
				}
				reads.Add(1)
				writeJSON(w, AccessDirectory{})
			})
			a.Client.HTTP = &http.Client{Transport: transport}
			a.Config.ProjectControl = &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: p1TestTokenFile(t)}
			updates := make(chan func(), 8)
			a.Update = func(fn func()) { updates <- fn }
			a.projectCreate = projectCreateState{Open: true, Loaded: true, Name: "待创建", Folder: "/synthetic/new-project"}
			a.submitProjectCreation()
			drainReading(t, updates, func() bool { return !a.projectCreate.Saving && !a.access.Loading })
			state := a.projectCreate
			requiref(t, !(!state.Open || state.Submitted || writes.Load() != 1 || reads.Load() != 1 || !strings.Contains(state.Message, code) || strings.Contains(state.Message, "设置已变化")), "did not recover a known conflict: %+v", state)
		})
	}
}

func TestProjectMenuOwnsCreationAndCommonOwnsStorage(t *testing.T) {
	a := settingsFixture()
	a.projectCreate.Loaded = true
	a.projectCreate.Suggestions = []projectSuggestion{{ID: "old", Name: "历史项目", Kind: "dataset"}}
	a.ChooseProjectFolder = func() (string, error) { return "/synthetic/new-project", nil }
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "新建项目")
	require(t, !(!a.projectCreate.Open || !tt.HasText("创建项目") || tt.HasText("关联已有官方数据组")), "single creation dialog not opened")
	fixtureImage(t, tt, "project-create-empty")
	clickProjectUI(t, tt, "添加文件夹")
	require(t, a.projectCreate.Folder == "/synthetic/new-project", "directory picker result lost")
	clickProjectUI(t, tt, "建议关联：历史项目")
	require(t, !(a.projectCreate.Selected == nil || a.projectCreate.Selected.ID != "old"), "suggestion did not reuse existing record")
	fixtureImage(t, tt, "project-create-suggestion")
	tt.Key(0, ui.KeyEscape)
	clickProjectUI(t, tt, "管理")
	require(t, !(!tt.HasText("编辑名称") || !tt.HasText("/synthetic/memlane")), "project context missing directory and actions")
	fixtureImage(t, tt, "project-context-menu")
	clickProjectUI(t, tt, "编辑名称")
	require(t, !(a.projectCreate.TargetProject != "p" || a.projectCreate.Selected == nil || a.projectCreate.Selected.ID != "p"), "editing did not pin current project")
	require(t, !(tt.HasText("源文件夹") || tt.HasText("添加文件夹") || !tt.HasText("保存名称")), "linked project exposes binding editor")
	fixtureImage(t, tt, "project-edit-name-only")
	tt.Key(0, ui.KeyEscape)
	clickProjectUI(t, tt, "设置")
	for _, label := range []string{"项目关联", "检查未保存的会话", "准备／核对通用记忆", "通用记忆存储"} {
		require(t, !(tt.HasText(label)), "scoped action remains global", label)
	}
	common := commonUIFixture()
	ct := ui.NewTester(common.View, 1200, 820)
	clickProjectUI(t, ct, "通用记忆菜单")
	require(t, !(!ct.HasText("通用记忆数据组") || !ct.HasText("准备／核对通用记忆")), "common storage controls missing")
	fixtureImage(t, ct, "common-storage-menu")
}

func TestProjectMenuReturnsToGlobalSettingsAndPreservesCreationDraft(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.settingsOrigin = nil
	a.projectCreate.Loaded = true
	tt := ui.NewTester(a.View, 1200, 820)
	a.openProjectSettings(0)
	tt.Frame()
	require(t, !(a.page != "知识" || a.kind != "管理" || a.access.OpenProject != "p"), "openProjectSettings did not open inline management tab")
	clickProjectUI(t, tt, "设置")
	require(t, !(a.page != "设置" || a.settingsOrigin != nil || a.access.OpenProject != ""), "project settings return loop")
	a.openProjectCreation("")
	a.projectCreate.Folder = "/synthetic/new-workspace"
	a.projectCreate.Open = false
	a.openProjectCreation("")
	require(t, a.projectCreate.Folder == "/synthetic/new-workspace", "closing dialog discarded draft")
}

func TestProjectSettingsBackLabelMatchesCommonKnowledgeOrigin(t *testing.T) {
	a := settingsFixture()
	a.Config.Common = []Project{{ID: "common", Name: "通用知识", Dataset: "common"}}
	a.page = "通用知识"
	a.state().Loaded = true
	tt := ui.NewTester(a.View, 1200, 820)
	a.openProjectSettings(0)
	tt.Frame()
	require(t, !(tt.HasText("返回项目")), "back label names a different destination")
	clickProjectUI(t, tt, "返回通用记忆")
	require(t, a.page == "通用知识", "back did not restore the common knowledge page")
}

func TestProjectVisibilityPersistsWithoutChangingProjectsOrNotices(t *testing.T) {
	a, q, _ := projectVisibilityFixture(t)
	p := a.Config.Projects[0]
	before := append([]Project(nil), a.Config.Projects...)
	failed, job := q.InboxFailed, q.Backlog
	requireNoErr(t, a.setProjectHidden(p, true))
	require(t, !(!a.projectIsHidden(p) || !reflect.DeepEqual(before, a.Config.Projects) || failed != q.InboxFailed || job != q.Backlog), "hiding changed project, notification or task data")
	other := p
	other.ID = "another-project"
	require(t, !(a.projectIsHidden(other)), "another project inherited hiding")
	other = p
	other.Dataset = "another-dataset"
	require(t, !(a.projectIsHidden(other)), "another dataset inherited hiding")
	reopened := New(a.Config, nil)
	reopened.Client.PolicyRevision = "new-policy"
	require(t, reopened.projectIsHidden(p), "reopening lost hiding preference")
	requireNoErr(t, reopened.setProjectHidden(p, false))
	require(t, !(New(a.Config, nil).projectIsHidden(p)), "restoring did not persist")
	path, _ := a.projectVisibilityPath()
	info, err := os.Stat(path)
	require(t, !(err != nil || info.Mode().Perm() != 0600), "visibility state is not private", err)
}

func projectVisibilityFixture(t *testing.T) (*App, *ProjectQueueState, AccessProject) {
	t.Helper()
	a, q := projectQueueFixture()
	a.Config.ClientStateFile = filepath.Join(t.TempDir(), "client-state.json")
	a.Update = nil
	q.Next, q.BacklogNext = time.Now().Add(time.Hour), time.Now().Add(time.Hour)
	return a, q, a.access.Directory.Projects[0]
}

func projectVisibilityTester(a *App) *ui.Tester {
	return ui.NewTester(func(c *ui.Context) {
		applyAppearance(a.effectiveDark(c.Theme().Dark))
		ui.Row(c).Fill().Children(func() {
			a.overviewNavigation(c)
			a.allProjectsDialog(c)
		})
	}, 1200, 820)
}

func TestProjectVisibilityMenuHideRestoreAndFilteredNavigation(t *testing.T) {
	a := overviewFixture(t)
	a.Update = nil
	a.Config.Projects[0].Name = "hide-target"
	a.Config.Projects[1].Name = "visible-target"
	p, second := a.Config.Projects[0], a.Config.Projects[1]
	tt := projectVisibilityTester(a)
	requireNoErr(t, tt.RightClick(p.Name))
	tt.CloseMenu()
	require(t, !(a.projectIsHidden(p)), "closing menu hid project")
	page, project := a.page, a.project
	requireNoErr(t, tt.RightClick(p.Name))
	requireNoErr(t, tt.ChooseMenuItem("隐藏项目"))
	if _, listed := tt.Find(p.Name); !a.projectIsHidden(p) || listed || a.page != page || a.project != project {
		t.Fatal("project did not hide or reading location changed")
	}
	requireNoErr(t, tt.Click(second.Name))
	require(t, !(a.project != 1 || a.page != "知识"), "filtered sidebar navigated to the wrong project")
	all := fmt.Sprintf("全部 %d", len(a.Config.Projects))
	requireNoErr(t, tt.Click(all))
	requireNoErr(t, tt.RightClick("全部项目："+p.Name))
	requireNoErr(t, tt.ChooseMenuItem("取消隐藏"))
	requireNoErr(t, tt.Click("关闭全部项目"))
	if _, listed := tt.Find(p.Name); a.projectIsHidden(p) || !listed || a.project != 1 {
		t.Fatal("project did not return to sidebar or reading location changed")
	}
	requireNoErr(t, tt.Click(all))
	requireNoErr(t, tt.Click("打开项目："+p.Name))
	require(t, !(a.project != 0 || a.allProjectsOpen), "opening the restored project did not navigate and close the dialog")
}

func TestProjectVisibilityRestoresWhenEveryProjectIsHidden(t *testing.T) {
	a := overviewFixture(t)
	a.Update = nil
	a.Config.Projects = a.Config.Projects[:1]
	p := a.Config.Projects[0]
	requireNoErr(t, a.setProjectHidden(p, true))
	tt := projectVisibilityTester(a)
	if _, listed := tt.Find(p.Name); listed {
		t.Fatal("hidden project is visible in the sidebar")
	}
	requireNoErr(t, tt.Click("全部 1"))
	if _, found := tt.Find("全部项目：" + p.Name); !found {
		t.Fatal("all-hidden projects cannot be recovered")
	}
	requireNoErr(t, tt.Click("取消隐藏项目："+p.Name))
	require(t, !(a.projectIsHidden(p) || !a.allProjectsOpen || a.page != "总览"), "restoring the only project changed the overview or closed the dialog")
	requireNoErr(t, tt.Click("关闭全部项目"))
	if _, listed := tt.Find(p.Name); !listed {
		t.Fatal("restored project did not appear in the sidebar")
	}
}

func TestProjectVisibilityCorruptStateIsNotOverwritten(t *testing.T) {
	a := overviewFixture(t)
	path, _ := a.projectVisibilityPath()
	requireNoErr(t, os.WriteFile(path, []byte("corrupt"), 0600))
	p := a.Config.Projects[0]
	require(t, !(a.projectIsHidden(p)), "unreadable preference hid a project")
	if err := a.setProjectHidden(p, true); err == nil {
		t.Fatal("corrupt state reported success")
	}
	if b, _ := os.ReadFile(path); string(b) != "corrupt" || a.projectIsHidden(p) {
		t.Fatal("failed save replaced state or hid project")
	}
}

func TestWritePrivateJSONFileRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "original.json")
	path := filepath.Join(dir, "preference.json")
	requireNoErr(t, os.WriteFile(target, []byte(`{"original":true}`), 0600))
	requireNoErr(t, os.Symlink(target, path))
	if err := writePrivateJSONFile(path, []byte(`{"original":false}`)); err == nil {
		t.Fatal("successfully replaced a symlink")
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != `{"original":true}` {
		t.Fatalf("symlink target changed: %s %v", raw, err)
	}
}

func TestProjectCatalogNonDisruptiveRefresh(t *testing.T) {
	const endpoint = "http://127.0.0.1:16231"
	old := api.CatalogItem{DocID: "old", DatasetID: "ds-1", ProjectID: "p1", Title: "原先的记忆", EffectiveDate: "2026-12-04", Kind: "knowledge"}
	added := api.CatalogItem{DocID: "added", DatasetID: "ds-1", ProjectID: "p1", Title: "补录的记忆", EffectiveDate: "2026-12-03", Kind: "knowledge"}
	for _, tc := range []struct {
		name string
		add  bool
	}{
		{"only project activity changed", false},
		{"new memory on a later page", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, updates := p1TestApp(t, endpoint, endpoint, p1TestTokenFile(t))
			var revision atomic.Int32
			revision.Store(1)
			a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				v := revision.Load()
				switch r.URL.Path {
				case "/api/capabilities":
					_ = writeJSON(w, ControlCapabilities{APIVersions: []string{"v1"}, ReadingContract: readingContract, Features: []string{"async_capture"}})
				case "/api/projects/p1":
					_ = writeJSON(w, api.ProjectView{ID: "p1", DatasetID: "ds-1", CatalogVersion: fmt.Sprint(v)})
				case "/api/knowledge":
					row, latest, changed, count := old, old.DocID, "2026-12-04T01:00:00Z", 35
					if v > 1 && tc.add {
						latest, changed, count = added.DocID, "2026-12-04T02:00:00Z", 36
						if r.URL.Query().Get("anchor_doc_id") == added.DocID {
							row = added
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"dataset_id": "ds-1", "project_id": "p1", "catalog_version": fmt.Sprint(v),
						"total_filtered": count, "items": []api.CatalogItem{row}, "has_more": true, "next_cursor": "next",
						"latest_change": map[string]string{"doc_id": latest, "changed_at": changed},
					})
				case "/api/knowledge/ds-1/old":
					_ = writeJSON(w, api.DocumentDetail{CatalogItem: old, Content: "正文 old"})
				case "/api/knowledge/ds-1/old/body", "/api/knowledge/ds-1/added/body":
					id := strings.Split(r.URL.Path, "/")[4]
					_ = writeJSON(w, api.DocumentBody{DatasetID: "ds-1", DocumentID: id, Content: "正文 " + id})
				default:
					http.NotFound(w, r)
				}
			})}
			p := a.access.Directory.Projects[0]
			q := a.projectQueueStateFor(p)
			a.loadProjectQueue(q, p)
			drainReading(t, updates, func() bool { return q.Loaded && !q.Loading })
			a.navigateKind("知识", 0, "知识")
			s := a.state()
			drainReading(t, updates, func() bool { return s.Selected != nil && s.Selected.BodyLoaded })
			s.ListScroll.Y, s.Knowledge.Detail = 320, true
			revision.Store(2)
			a.loadProjectQueue(q, p)
			drainReading(t, updates, func() bool { return !q.Loading && !s.Loading && s.Knowledge.CheckedVersion == "2" })
			if !tc.add {
				require(t, s.Knowledge.PendingChange.DocID == "", "identical memories triggered the new-memory banner")
				return
			}
			drainReading(t, updates, func() bool { return s.Knowledge.PendingChange.DocID != "" })
			require(t, !(s.Selected.ID != old.DocID || s.ListScroll.Y != 320), "notification interrupted the current reader")
			tt := ui.NewTester(a.View, 1200, 820)
			tt.Frame()
			requireNoErr(t, tt.Click("查看记忆"))
			drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
			requiref(t, !(len(s.Items) == 0 || s.Items[0].ID != added.DocID || s.Selected == nil || s.Selected.Body != "正文 added"), "clicked banner but list and reader did not open the newly published memory: first=%v selected=%v", s.Items, s.Selected)
		})
	}
}
