package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type Item = api.Item

func itemKey(i Item) string {
	user := ""
	if i.Session != nil {
		user = i.Session.User
	}
	return i.Dataset + "/" + i.Kind + "/" + user + "/" + i.ID
}

func isKnowledge(i Item) bool {
	return strings.Contains(i.Kind, "知识") || i.Kind == "knowledge"
}

type State struct {
	HistoryDirty                         bool
	Open, Focus, Loading, Loaded         bool
	Query, Scope, Type, Error, Submitted string
	Rows                                 []Item
	Selection                            int
	KeyboardSelection                    bool
	Scroll                               ui.ScrollState
	Reveal                               bool
	lastSelIndY                          float32
	request, lastPublishSeq              uint64
	cancel                               context.CancelFunc
}

type Searcher interface {
	Search(context.Context, api.SearchRequest) (api.SearchResponse, error)
	RecentSearch(context.Context, int) (api.RecentSearchResponse, error)
}

type Publication struct {
	Sequence     uint64
	Rows         []Item
	Err          error
	Message      string
	Loaded, Done bool
}

type Fetcher func(context.Context, string, func(Publication))

type Deps struct {
	Dispatcher      shell.Dispatcher
	Router          shell.Router
	Fence           shell.SessionFence
	Theme           shell.ThemeProvider
	Client          *api.Client
	ClientFactory   func() (Searcher, error)
	Searcher        Searcher
	Catalog         func(scope string) []shell.ProjectRef
	TargetProject   func() (shell.ProjectRef, bool)
	ProjectName     func(datasetID string) string
	OnRememberQuery func(query, scope string)
	OnOpenItem      func(item Item) error
	OnRestoreOrigin func()
	OnTrigger       func()
	ReadingDenied   func(error) bool
	CanDispatch     func() bool
	Fetch           func(scope string) Fetcher
	RenderIcon      func(*ui.Context, Item)
	RenderMetadata  func(*ui.Context, Item)
	ItemText        func(Item, string) (string, string)
	ItemDate        func(Item) string
}

type Controller struct {
	Deps
	State *State
}

func New(deps Deps) Controller {
	return Controller{Deps: deps, State: &State{Type: "全部"}}
}

func (c *Controller) catalog(scope string) []shell.ProjectRef {
	if c.Catalog == nil {
		return nil
	}
	return c.Catalog(scope)
}

func (c *Controller) Signature() string {
	s := c.State
	var b strings.Builder
	if c.Fence != nil {
		b.WriteString(c.Fence.ReadingIdentity())
	}
	for _, value := range []string{strings.TrimSpace(s.Query), s.Scope} {
		fmt.Fprintf(&b, "/%d:%s", len(value), value)
	}
	for _, p := range c.catalog(s.Scope) {
		fmt.Fprintf(&b, "/%d:%s/%d:%s", len(p.ID), p.ID, len(p.DatasetID), p.DatasetID)
	}
	return b.String()
}

func (c *Controller) Open(restore bool, activePage string, currentProject shell.ProjectRef, hasCurrent bool) {
	s := c.State
	if s.Open {
		s.Focus = true
		return
	}
	hasCached := strings.TrimSpace(s.Query) != "" && (s.Loaded || len(s.Rows) > 0 || s.Submitted != "")
	if !restore && !hasCached {
		s.Scope, s.Query, s.Type = "", "", "全部"
		if hasCurrent && (activePage == "知识" || activePage == "图谱" || activePage == "project" || activePage == "graph") {
			s.Scope = currentProject.ID
		}
	}
	if s.Type == "" {
		s.Type = "全部"
	}
	s.Open, s.Focus, s.Reveal = true, true, true
	if strings.TrimSpace(s.Query) == "" {
		c.Submit()
	}
}

func (c *Controller) cancelRequest() {
	s := c.State
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.request++
	s.Loading = false
}

func (c *Controller) Close() {
	c.cancelRequest()
	c.State.Open, c.State.HistoryDirty = false, false
}

func (c *Controller) Invalidate(dataset string) {
	c.Close()
	s := c.State
	s.Submitted = ""
	if dataset == "" {
		s.Rows, s.Loaded = nil, false
		return
	}
	rows := s.Rows[:0]
	for _, row := range s.Rows {
		if !api.SameDataset(row.Dataset, dataset) {
			rows = append(rows, row)
		}
	}
	clear(s.Rows[len(rows):])
	s.Rows = rows
}

func (c *Controller) CancelChanged() {
	c.cancelRequest()
	s := c.State
	s.Error, s.Submitted, s.Rows = "", "", nil
	s.Selection, s.KeyboardSelection, s.Loaded = 0, false, false
}

func (c *Controller) ToggleCurrentProject(projectID string) {
	if projectID == "" {
		return
	}
	s := c.State
	submitted := strings.TrimSpace(s.Query) == "" || s.Submitted == c.Signature()
	if s.Scope == projectID {
		s.Scope = ""
	} else {
		s.Scope = projectID
	}
	if !submitted {
		c.CancelChanged()
	}
	c.resetSelection()
	if submitted {
		c.Submit()
	}
}

func (c *Controller) SetType(kind string) {
	if kind == "记忆" {
		kind = "知识"
	}
	c.State.Type = kind
	c.resetSelection()
}

func (c *Controller) resetSelection() {
	s := c.State
	s.Selection, s.KeyboardSelection, s.Scroll.Y, s.Focus, s.Reveal = 0, false, 0, true, true
}

func (c *Controller) Submit() { c.submit(false) }
func (c *Controller) Retry()  { c.submit(true) }

func (c *Controller) submit(retry bool) {
	s := c.State
	query, signature := strings.TrimSpace(s.Query), c.Signature()
	if s.Loading && s.Submitted == signature {
		return
	}
	if query != "" && !retry && c.OnRememberQuery != nil {
		c.OnRememberQuery(query, s.Scope)
	}
	if c.Dispatcher == nil || c.CanDispatch != nil && !c.CanDispatch() {
		return
	}
	c.cancelRequest()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	s.cancel = cancel
	s.lastPublishSeq = 0
	s.Submitted, s.Loading, s.Loaded, s.Error = signature, true, false, ""
	s.Selection, s.KeyboardSelection = 0, false
	request, snapshot := s.request, shell.CaptureFence(c.Fence)
	dispatch := c.Dispatcher
	var fetch Fetcher
	if c.Fetch != nil {
		fetch = c.Fetch(s.Scope)
	}
	if fetch == nil {
		fetch = c.APIFetcher(s.Scope)
	}
	go func() {
		defer cancel()
		fetch(ctx, query, func(p Publication) {
			dispatch.Dispatch(func() {
				if request != s.request || p.Sequence < s.lastPublishSeq {
					return
				}
				if signature != c.Signature() || (c.Fence != nil && !snapshot.Valid(c.Fence)) {
					s.Loading = false
					return
				}
				c.publish(query, p)
			})
		})
	}()
}

func (c *Controller) publish(query string, p Publication) {
	s := c.State
	s.lastPublishSeq = p.Sequence
	var apiErr *api.APIError
	denied := errors.As(p.Err, &apiErr) && (apiErr.IsUnauthorized() || apiErr.IsForbidden())
	if p.Err != nil && c.ReadingDenied != nil {
		denied = denied || c.ReadingDenied(p.Err)
	}
	if denied && c.Fence != nil {
		c.Invalidate("")
		c.Fence.InvalidateReading()
		return
	}
	if p.Done {
		s.Loading = false
	}
	if p.Err != nil && query == "" {
		s.Error = p.Message
		return
	}
	if p.Done || p.Message != "" {
		s.Error = p.Message
	}
	previousKey := ""
	if s.KeyboardSelection && s.Selection >= 0 {
		if visible := c.VisibleRows(); s.Selection < len(visible) {
			previousKey = itemKey(visible[s.Selection])
		}
	}
	out := make([]Item, 0, len(p.Rows))
	seen := make(map[string]bool, len(p.Rows))
	for _, knowledge := range []bool{true, false} {
		for _, row := range p.Rows {
			key := itemKey(row)
			if isKnowledge(row) == knowledge && !seen[key] {
				out = append(out, row)
				seen[key] = true
			}
		}
	}
	s.Rows = out
	s.Reveal = s.Reveal || !s.Loaded || len(out) > 0
	s.Loaded = p.Loaded
	if !s.KeyboardSelection {
		s.Scroll.Y = 0
	} else if previousKey != "" {
		rows := c.VisibleRows()
		s.Selection = min(s.Selection, max(0, len(rows)-1))
		for n, row := range rows {
			if itemKey(row) == previousKey {
				s.Selection = n
				break
			}
		}
	}
}

func (c *Controller) VisibleRows() []Item {
	s := c.State
	if (s.Loading && !s.Loaded) || s.Submitted != c.Signature() {
		return nil
	}
	if s.Type != "知识" && s.Type != "原始记录" {
		return s.Rows
	}
	var rows []Item
	for _, row := range s.Rows {
		if isKnowledge(row) == (s.Type == "知识") {
			rows = append(rows, row)
		}
	}
	return rows
}

func (c *Controller) SubmitOrOpen() {
	s := c.State
	if rows := c.VisibleRows(); s.KeyboardSelection && !s.Loading && s.Loaded && len(rows) > 0 {
		c.OpenResult(rows[max(0, min(s.Selection, len(rows)-1))])
		return
	}
	c.Submit()
}

func (c *Controller) OpenResult(row Item) {
	s := c.State
	if row.ReadingState == "unavailable" {
		return
	}
	var err error
	if c.OnOpenItem != nil {
		err = c.OnOpenItem(row)
	} else if c.Router != nil {
		err = c.Router.OpenItem(shell.ItemTarget{DatasetID: row.Dataset, ItemID: row.ID,
			Kind: row.Kind, SourceDocument: row.SourceDocument, Title: row.Title, Date: row.Date, Preview: row.Preview})
	}
	if err != nil {
		s.Error = err.Error()
		return
	}
	if s.Open {
		c.Close()
	}
}

func (c *Controller) ReturnToSearch() {
	if c.OnRestoreOrigin != nil {
		c.OnRestoreOrigin()
	}
	c.Open(true, "", shell.ProjectRef{}, false)
}

func (c *Controller) tokens(ctx *ui.Context) *kitui.Tokens {
	if c.Theme != nil {
		if tokens := c.Theme.Tokens(); tokens != nil {
			return tokens
		}
	}
	return kitui.TokensFor(ctx.Theme().Dark)
}
