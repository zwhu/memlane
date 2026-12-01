package gateway

import (
	"context"
	"database/sql"
	"strings"
)

func (s *Server) addChildrenPreviews(ctx context.Context, tx *sql.Tx, items []rawItem) error {
	var parents []string
	var args []any
	for i, item := range items {
		if item.Kind == "session" && item.ChildCount > 0 {
			parents = append(parents, "(?,?,?,?,?,?,?)")
			args = append(args, i, item.ProjectID, item.DatasetID, item.SessionID, item.AgentID, item.UserID, item.Archived)
		}
	}
	if len(parents) == 0 {
		return nil
	}
	// The ordinal retains the exact parent even when subjects reuse the same session ID.
	query := `WITH parents(ordinal,project_id,dataset,session,agent,user,archived) AS (VALUES ` + strings.Join(parents, ",") + `),
		children AS (SELECT p.ordinal,` + rawSessionColumns + `
			FROM ` + s.rawDirectory() + ` x JOIN parents p ON memlane_catalog_identity(x.dataset_id)=memlane_catalog_identity(p.dataset)
			AND x.parent_session_id=p.session AND (p.archived=0 OR (x.agent_id=p.agent AND x.user_id=p.user))
			WHERE x.is_top_level=0 AND x.auxiliary_kind<>'codex_title')
		SELECT * FROM (SELECT ROW_NUMBER() OVER(PARTITION BY ordinal ORDER BY k1,k3,k4) AS rank, children.* FROM children)
		WHERE rank<=5 ORDER BY ordinal,rank`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rank, ordinal int
		child, err := scanRawWithPrefix(rows, []any{&rank, &ordinal})
		if err != nil {
			return err
		}
		parent := &items[ordinal]
		parent.ChildrenPreview = append(parent.ChildrenPreview, child.item)
		parent.ChildrenHasMore = parent.ChildCount > len(parent.ChildrenPreview)
	}
	return rows.Err()
}
