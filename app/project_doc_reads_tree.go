package app

import (
	"cmp"
	"slices"
	"strings"

	"github.com/zwhu/memlane/app/api"
)

const (
	docTreeRowBudget = 36
	docTreePeekLimit = 3
	docTreeNormLimit = 12
	docTreeAutoFull  = 6
)

type docReadTreeNode struct {
	Name             string
	Path             string
	Pre              string
	IsFile           bool
	Item             *api.ProjectDocReadItem
	Children         []*docReadTreeNode
	DailySessions    []int
	Sessions30d      int
	Sessions90d      int
	RootSessionCount int
	TotalDocs        int
	ReadDocs         int
	GitIgnored       bool
}

type docReadTreeRowKind uint8

const (
	docRowFolder docReadTreeRowKind = iota
	docRowFile
	docRowTailZero
	docRowTailMore
)

type docReadTreeRow struct {
	Kind          docReadTreeRowKind
	Depth         int
	Node          *docReadTreeNode
	ParentPath    string
	MoreCount     int
	MoreReadCount int
	ZeroCount     int
}

type docReadDirLayout struct {
	Shown         []*docReadTreeNode
	MoreCount     int
	MoreReadCount int
	ZeroCount     int
}

func docTreeNodeSessions(n *docReadTreeNode, rangeDays int) int {
	if n == nil {
		return 0
	}
	if rangeDays == 90 {
		return n.Sessions90d
	}
	return n.Sessions30d
}

func docTreeNodeLastRead(n *docReadTreeNode, rangeDays int) string {
	if n == nil || !n.IsFile || n.Item == nil {
		return ""
	}
	_, last := itemRangeStats(*n.Item, rangeDays)
	return last
}

func normalizeDirKey(p string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")), "/"))
}

// buildDocReadTree builds a Rule 1 compressed hot-path directory tree from flat items + dir summaries.
// Rule 1: top-level (depth == 0) files are strictly repository root files; top-level subdirectories
// ALWAYS remain directory rows (never flattened into root files), while single-child directory chains
// merge (e.g. ".agent/skills") and single-file subdirectories at depth >= 1 compress into prefixed file rows.
func buildDocReadTree(resp api.ProjectDocReadsResponse, rangeDays int) *docReadTreeNode {
	ignoredSet := make(map[string]bool, len(resp.IgnoredRoots))
	for _, r := range resp.IgnoredRoots {
		if k := normalizeDirKey(r); k != "" {
			ignoredSet[k] = true
		}
	}
	dirMap := make(map[string]api.ProjectDocReadDir, len(resp.Dirs))
	for _, d := range resp.Dirs {
		if k := normalizeDirKey(d.Path); k != "" {
			dirMap[k] = d
		}
	}

	type rawNode struct {
		name, path string
		kids       map[string]*rawNode
		item       *api.ProjectDocReadItem
		ignored    bool
	}
	mkRaw := func(name, p string) *rawNode {
		return &rawNode{name: name, path: p, kids: map[string]*rawNode{}, ignored: ignoredSet[normalizeDirKey(p)]}
	}
	rawRoot := mkRaw("", "")

	for i := range resp.Items {
		it := resp.Items[i]
		cnt, _ := itemRangeStats(it, rangeDays)
		if cnt <= 0 && !it.ExistsOnDisk {
			continue
		}
		cleanPath := strings.Trim(strings.TrimSpace(strings.ReplaceAll(it.Path, "\\", "/")), "/")
		if cleanPath == "" {
			continue
		}
		parts := strings.Split(cleanPath, "/")
		cur := rawRoot
		for idx, seg := range parts {
			p := strings.Join(parts[:idx+1], "/")
			next, ok := cur.kids[seg]
			if !ok {
				next = mkRaw(seg, p)
				cur.kids[seg] = next
			}
			if ignoredSet[normalizeDirKey(p)] {
				next.ignored = true
			}
			cur = next
		}
		itemCopy := it
		cur.item = &itemCopy
		if it.GitIgnored {
			cur.ignored = true
		}
	}

	var compress func(k *docReadTreeNode, allowFileFlatten bool) *docReadTreeNode
	compress = func(k *docReadTreeNode, allowFileFlatten bool) *docReadTreeNode {
		for !k.IsFile && len(k.Children) == 1 {
			only := k.Children[0]
			if only.IsFile {
				if !allowFileFlatten {
					break
				}
				only.Pre = k.Name + "/" + only.Pre
				only.GitIgnored = only.GitIgnored || k.GitIgnored
				k = only
			} else {
				only.Name = k.Name + "/" + only.Name
				only.GitIgnored = only.GitIgnored || k.GitIgnored
				k = only
			}
		}
		return k
	}

	var convert func(r *rawNode, depth int) *docReadTreeNode
	convert = func(r *rawNode, depth int) *docReadTreeNode {
		isRoot := depth == 0
		if r.item != nil && len(r.kids) == 0 {
			cnt, _ := itemRangeStats(*r.item, rangeDays)
			readDocs := 0
			if cnt > 0 {
				readDocs = 1
			}
			return &docReadTreeNode{
				Name:             r.name,
				Path:             r.item.Path,
				IsFile:           true,
				Item:             r.item,
				DailySessions:    r.item.DailySessions,
				Sessions30d:      r.item.Sessions30d,
				Sessions90d:      r.item.Sessions90d,
				RootSessionCount: r.item.RootSessionCount,
				TotalDocs:        1,
				ReadDocs:         readDocs,
				GitIgnored:       r.ignored || r.item.GitIgnored,
			}
		}
		node := &docReadTreeNode{
			Name:       r.name,
			Path:       r.path,
			GitIgnored: r.ignored,
		}
		if r.item != nil {
			// Rare case: path is both a file and a directory prefix; keep file as direct child.
			leaf := convert(&rawNode{name: r.name, path: r.path, item: r.item, ignored: r.ignored}, depth+1)
			node.Children = append(node.Children, leaf)
		}
		// Rule 1:
		// - depth == 0 (repo root): never flatten top-level subdirs into root files.
		// - depth == 1 with only 1 child dir: don't flatten that child dir into a file so
		//   single-chain dirs like .agent/skills/ merge at top level above dual-code-review/SKILL.md.
		// - depth >= 2 (or depth == 1 with siblings): allow flattening single-file subtrees
		//   including multi-level single-file chains like routes/user/profile/README.md.
		allowFileFlatten := depth >= 2 || (depth == 1 && (len(r.kids) > 1 || r.item != nil))
		for _, childRaw := range r.kids {
			child := convert(childRaw, depth+1)
			child = compress(child, allowFileFlatten)
			node.Children = append(node.Children, child)
		}
		// Aggregate total/read counts and fallback session metrics.
		maxDaily := make([]int, 91)
		max30, max90, maxRoot := 0, 0, 0
		allKidsIgnored := len(node.Children) > 0
		for _, k := range node.Children {
			node.TotalDocs += k.TotalDocs
			node.ReadDocs += k.ReadDocs
			if !k.GitIgnored {
				allKidsIgnored = false
			}
			if k.Sessions30d > max30 {
				max30 = k.Sessions30d
			}
			if k.Sessions90d > max90 {
				max90 = k.Sessions90d
			}
			if k.RootSessionCount > maxRoot {
				maxRoot = k.RootSessionCount
			}
			if len(k.DailySessions) > 0 {
				off := 91 - len(k.DailySessions)
				for i, v := range k.DailySessions {
					di := off + i
					if di >= 0 && di < 91 && v > maxDaily[di] {
						maxDaily[di] = v
					}
				}
			}
		}
		if !isRoot && allKidsIgnored {
			node.GitIgnored = true
		}
		if d, ok := dirMap[normalizeDirKey(node.Path)]; ok {
			node.DailySessions = d.DailySessions
			node.Sessions30d = d.Sessions30d
			node.Sessions90d = d.Sessions90d
			node.RootSessionCount = d.RootSessionCount
			if d.GitIgnored {
				node.GitIgnored = true
			}
		} else {
			node.DailySessions = maxDaily
			node.Sessions30d = max30
			node.Sessions90d = max90
			node.RootSessionCount = maxRoot
		}
		return node
	}

	root := convert(rawRoot, 0)
	// Ensure compressed directory chains re-bind to their final compressed path in dirMap.
	var rebindDirs func(n *docReadTreeNode)
	rebindDirs = func(n *docReadTreeNode) {
		if n == nil || n.IsFile {
			return
		}
		if n.Path != "" {
			if d, ok := dirMap[normalizeDirKey(n.Path)]; ok {
				n.DailySessions = d.DailySessions
				n.Sessions30d = d.Sessions30d
				n.Sessions90d = d.Sessions90d
				n.RootSessionCount = d.RootSessionCount
				if d.GitIgnored {
					n.GitIgnored = true
				}
			}
		}
		for _, c := range n.Children {
			rebindDirs(c)
		}
	}
	rebindDirs(root)
	return root
}

func sortDocReadTreeChildren(children []*docReadTreeNode, rangeDays int, sortAsc bool) []*docReadTreeNode {
	out := append([]*docReadTreeNode(nil), children...)
	slices.SortFunc(out, func(a, b *docReadTreeNode) int {
		// Files first, directories second within the same level.
		if a.IsFile != b.IsFile {
			if a.IsFile {
				return -1
			}
			return 1
		}
		sa := docTreeNodeSessions(a, rangeDays)
		sb := docTreeNodeSessions(b, rangeDays)
		if !sortAsc {
			if d := cmp.Compare(sb, sa); d != 0 {
				return d
			}
			if a.IsFile {
				if d := cmp.Compare(docTreeNodeLastRead(b, rangeDays), docTreeNodeLastRead(a, rangeDays)); d != 0 {
					return d
				}
			}
			if d := cmp.Compare(a.Name, b.Name); d != 0 {
				return d
			}
			return cmp.Compare(a.Path, b.Path)
		}
		if d := cmp.Compare(sa, sb); d != 0 {
			return d
		}
		if sa == 0 {
			ua := a.RootSessionCount == 0 && a.Sessions90d == 0
			ub := b.RootSessionCount == 0 && b.Sessions90d == 0
			if ua != ub {
				if ua {
					return -1
				}
				return 1
			}
		}
		if d := cmp.Compare(a.Name, b.Name); d != 0 {
			return d
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return out
}

func layoutDocReadDir(n *docReadTreeNode, treeOpen map[string]string, rangeDays int, sortAsc bool) docReadDirLayout {
	if n == nil || len(n.Children) == 0 {
		return docReadDirLayout{}
	}
	kids := sortDocReadTreeChildren(n.Children, rangeDays, sortAsc)
	var zeroFiles []*docReadTreeNode
	for _, k := range kids {
		if k.IsFile && docTreeNodeSessions(k, rangeDays) == 0 {
			zeroFiles = append(zeroFiles, k)
		}
	}
	foldZero := len(zeroFiles) > 3 && treeOpen[n.Path+"#zero"] != "open"
	rest := kids
	if foldZero {
		rest = make([]*docReadTreeNode, 0, len(kids)-len(zeroFiles))
		for _, k := range kids {
			if !(k.IsFile && docTreeNodeSessions(k, rangeDays) == 0) {
				rest = append(rest, k)
			}
		}
	}
	mode := treeOpen[n.Path]
	lim := docTreeNormLimit
	switch mode {
	case "all":
		lim = len(rest)
	case "peek":
		lim = docTreePeekLimit
	}
	shown := rest
	if len(rest) > lim+2 {
		shown = rest[:lim]
	}
	more := len(rest) - len(shown)
	if more > 0 {
		moreRead := 0
		for _, k := range rest[len(shown):] {
			if docTreeNodeSessions(k, rangeDays) > 0 {
				moreRead++
			}
		}
		// In ascending mode (会话 ↑), keep the top "N 篇未被读取" row independent so it is
		// never swallowed into the bottom "其余 M 项" row.
		if sortAsc && foldZero {
			return docReadDirLayout{Shown: shown, MoreCount: more, MoreReadCount: moreRead, ZeroCount: len(zeroFiles)}
		}
		totalMore := more
		if foldZero {
			totalMore += len(zeroFiles)
		}
		return docReadDirLayout{Shown: shown, MoreCount: totalMore, MoreReadCount: moreRead}
	}
	zeroCount := 0
	if foldZero {
		zeroCount = len(zeroFiles)
	}
	return docReadDirLayout{Shown: shown, ZeroCount: zeroCount}
}

func autoExpandDocReadTree(root *docReadTreeNode, rangeDays int, sortAsc bool) map[string]string {
	open := map[string]string{"": "all"}
	if root == nil {
		return open
	}
	rowsAdded := func(n *docReadTreeNode) int {
		l := layoutDocReadDir(n, open, rangeDays, sortAsc)
		add := len(l.Shown)
		if l.MoreCount > 0 {
			add++
		}
		if l.ZeroCount > 0 {
			add++
		}
		return add
	}
	topLayout := layoutDocReadDir(root, open, rangeDays, sortAsc)
	visible := len(topLayout.Shown) + 2

	type queueItem struct {
		node  *docReadTreeNode
		depth int
	}
	var q []queueItem
	for _, k := range topLayout.Shown {
		if !k.IsFile {
			q = append(q, queueItem{node: k, depth: 0})
		}
	}
	for guard := 0; len(q) > 0 && guard < 200; guard++ {
		slices.SortFunc(q, func(a, b queueItem) int {
			if d := cmp.Compare(docTreeNodeSessions(b.node, rangeDays), docTreeNodeSessions(a.node, rangeDays)); d != 0 {
				return d
			}
			return cmp.Compare(a.node.Path, b.node.Path)
		})
		cur := q[0]
		q = q[1:]
		n := cur.node
		if docTreeNodeSessions(n, rangeDays) <= 0 || cur.depth >= 2 {
			continue
		}
		nonZero := 0
		for _, k := range n.Children {
			if docTreeNodeSessions(k, rangeDays) > 0 {
				nonZero++
			}
		}
		if nonZero > docTreeAutoFull {
			open[n.Path] = "peek"
		} else {
			open[n.Path] = "full"
		}
		cost := rowsAdded(n)
		if visible+cost > docTreeRowBudget {
			delete(open, n.Path)
			continue
		}
		visible += cost
		for _, k := range layoutDocReadDir(n, open, rangeDays, sortAsc).Shown {
			if !k.IsFile {
				q = append(q, queueItem{node: k, depth: cur.depth + 1})
			}
		}
	}
	return open
}

func flattenDocReadTree(root *docReadTreeNode, treeOpen map[string]string, rangeDays int, sortAsc bool) []docReadTreeRow {
	if root == nil {
		return nil
	}
	var out []docReadTreeRow
	var walk func(n *docReadTreeNode, depth int)
	walk = func(n *docReadTreeNode, depth int) {
		l := layoutDocReadDir(n, treeOpen, rangeDays, sortAsc)
		if sortAsc && l.ZeroCount > 0 {
			out = append(out, docReadTreeRow{Kind: docRowTailZero, Depth: depth, ParentPath: n.Path, ZeroCount: l.ZeroCount})
		}
		for _, k := range l.Shown {
			if k.IsFile {
				out = append(out, docReadTreeRow{Kind: docRowFile, Depth: depth, Node: k, ParentPath: n.Path})
			} else {
				out = append(out, docReadTreeRow{Kind: docRowFolder, Depth: depth, Node: k, ParentPath: n.Path})
				if treeOpen[k.Path] != "" {
					walk(k, depth+1)
				}
			}
		}
		if l.MoreCount > 0 {
			out = append(out, docReadTreeRow{Kind: docRowTailMore, Depth: depth, ParentPath: n.Path, MoreCount: l.MoreCount, MoreReadCount: l.MoreReadCount})
		}
		if !sortAsc && l.ZeroCount > 0 {
			out = append(out, docReadTreeRow{Kind: docRowTailZero, Depth: depth, ParentPath: n.Path, ZeroCount: l.ZeroCount})
		}
	}
	walk(root, 0)
	return out
}

func fitPrefixSegments(pre string, maxRunes int) string {
	if pre == "" || len([]rune(pre)) <= maxRunes {
		return pre
	}
	rawSegs := strings.Split(strings.Trim(pre, "/"), "/")
	segs := make([]string, 0, len(rawSegs))
	for _, s := range rawSegs {
		if s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 {
		return ""
	}
	out := ""
	for i := len(segs) - 1; i >= 0; i-- {
		cand := segs[i] + "/" + out
		if len([]rune("…/"+cand)) > maxRunes {
			break
		}
		out = cand
	}
	if out == "" {
		lastSeg := segs[len(segs)-1]
		if len(segs) == 1 {
			return middleEllipsisPath(lastSeg, max(6, maxRunes-1)) + "/"
		}
		return "…/" + middleEllipsisPath(lastSeg, max(6, maxRunes-3)) + "/"
	}
	return "…/" + out
}
