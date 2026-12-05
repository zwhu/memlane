package legacyupgrade

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	textindex "github.com/zwhu/memlane/core/engine/native/internal/lexical"
)

const (
	GraphLexicalTargetEntity = "entity"
	GraphLexicalTargetEdge   = "edge"
	maxGraphLexicalTextRunes = 2048
	graphEligibleMatchBudget = 24
)

func graphEntityTexts(name, entityType string, normAliases []string, summary string) (display, lexical string) {
	name = strings.TrimSpace(name)
	normalizedName := textindex.NormalizeText(name)
	label := name
	if entityType = strings.TrimSpace(entityType); entityType != "" {
		label = strings.TrimSpace(name + " (" + entityType + ")")
	}
	aliases := slices.Compact(slices.Sorted(slices.Values(normAliases)))
	aliases = slices.DeleteFunc(aliases, func(alias string) bool { return alias == "" || alias == normalizedName })
	slices.Sort(aliases)
	const separator = " | "
	join := func(parts ...string) string {
		return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), separator)
	}
	summary = strings.TrimSpace(summary)
	display = join(label, strings.Join(aliases, ", "), summary)
	lexical = display
	// Keep the normalized alias searchable when tokenization splits the display name.
	if normalizedName != "" && name != normalizedName && slices.Contains(normAliases, normalizedName) {
		lexical = join(lexical, normalizedName)
	}
	if utf8.RuneCountInString(display) <= maxGraphLexicalTextRunes {
		return display, lexical
	}

	label, _ = truncateRunes(label, maxGraphLexicalTextRunes)
	budget := maxGraphLexicalTextRunes - utf8.RuneCountInString(label)
	summary, _ = truncateRunes(summary, max(0, budget-len(separator)))
	if summary != "" {
		budget -= len(separator) + utf8.RuneCountInString(summary)
	}
	aliasCount := 0
	if budget > len(separator) {
		budget -= len(separator)
		for _, alias := range aliases {
			length := utf8.RuneCountInString(alias)
			if aliasCount > 0 {
				length += len(", ")
			}
			if length > budget {
				break
			}
			aliasCount++
			budget -= length
		}
	}
	return join(label, strings.Join(aliases[:aliasCount], ", "), summary), lexical
}

func graphEdgeLexicalText(factText, srcName, rel, dstName string) string {
	text := strings.TrimSpace(factText)
	if text == "" {
		parts := []string{strings.TrimSpace(srcName), strings.TrimSpace(rel), strings.TrimSpace(dstName)}
		text = strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " ")
	}
	return text
}

type graphLexicalRow struct {
	ID                        int64
	DatasetID, Kind, TargetID string
	Text, ContentHash         string
	lexicalText               string // Full source text used when writing the lexical index and content hash.
}

const graphEntityLexicalRowsSQL = `SELECT e.dataset_id,e.id,e.name,e.entity_type,e.summary,
 (SELECT json_group_array(a.norm_alias ORDER BY a.norm_alias) FROM entity_aliases a
  WHERE a.dataset_id=e.dataset_id AND a.entity_id=e.id)
 FROM entities e WHERE 1=1`

const graphEdgeLexicalRowsSQL = `SELECT g.dataset_id,g.id,g.fact_text,src.name,g.rel,dst.name
 FROM edges g
 JOIN entities src ON src.dataset_id=g.dataset_id AND src.id=g.src_id
 JOIN entities dst ON dst.dataset_id=g.dataset_id AND dst.id=g.dst_id
 WHERE g.superseded_by IS NULL`

func scanGraphEntityLexical(rows *sql.Rows) (graphLexicalRow, error) {
	row := graphLexicalRow{Kind: GraphLexicalTargetEntity}
	var name, typ, summary, rawAliases string
	if err := rows.Scan(&row.DatasetID, &row.TargetID, &name, &typ, &summary, &rawAliases); err != nil {
		return row, err
	}
	var aliases []string
	if err := json.Unmarshal([]byte(rawAliases), &aliases); err != nil {
		return row, err
	}
	row.Text, row.lexicalText = graphEntityTexts(name, typ, aliases, summary)
	return row, nil
}

func scanGraphEdgeLexical(rows *sql.Rows) (graphLexicalRow, error) {
	row := graphLexicalRow{Kind: GraphLexicalTargetEdge}
	var fact, src, rel, dst string
	if err := rows.Scan(&row.DatasetID, &row.TargetID, &fact, &src, &rel, &dst); err != nil {
		return row, err
	}
	row.Text = graphEdgeLexicalText(fact, src, rel, dst)
	row.lexicalText = row.Text
	return row, nil
}

func insertGraphFTSTx(ctx context.Context, tx *sql.Tx, id int64, exactTokens, ftsTokens string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO graph_fts(rowid,exact_tokens,fts_tokens) VALUES(?,?,?)`, id, exactTokens, ftsTokens)
	return err
}

func deleteGraphFTSTx(ctx context.Context, tx *sql.Tx, id int64, exactTokens, ftsTokens string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO graph_fts(graph_fts,rowid,exact_tokens,fts_tokens) VALUES('delete',?,?,?)`, id, exactTokens, ftsTokens)
	return err
}

func insertGraphLexicalTx(ctx context.Context, tx *sql.Tx, row graphLexicalRow, hash, stamp string) (bool, error) {
	exact, tokens := textindex.TokenizeForIndex(row.lexicalText, "", "")
	var id int64
	err := tx.QueryRowContext(ctx, `INSERT OR IGNORE INTO graph_lexical
 (dataset_id,target_kind,target_id,text,exact_tokens,fts_tokens,content_hash,updated_at) VALUES(?,?,?,?,?,?,?,?) RETURNING id`,
		row.DatasetID, row.Kind, row.TargetID, row.Text, exact, tokens, hash, stamp).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = insertGraphFTSTx(ctx, tx, id, exact, tokens)
	return err == nil, err
}

func seedGraphLexicalMigrationTx(ctx context.Context, tx *sql.Tx) error {
	stamp := nowText()
	for _, source := range []struct {
		query string
		scan  func(*sql.Rows) (graphLexicalRow, error)
	}{
		{graphEntityLexicalRowsSQL, scanGraphEntityLexical},
		{graphEdgeLexicalRowsSQL, scanGraphEdgeLexical},
	} {
		if err := seedGraphLexicalRows(ctx, tx, source.query, source.scan, stamp); err != nil {
			return err
		}
	}
	return nil
}

func seedGraphLexicalRows(ctx context.Context, tx *sql.Tx, query string, scan func(*sql.Rows) (graphLexicalRow, error), stamp string) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scan(rows)
		if err != nil {
			return err
		}
		if row.Text == "" {
			continue
		}
		if _, err := upsertGraphLexicalTx(ctx, tx, row, stamp); err != nil {
			return err
		}
	}
	return rows.Err()
}

func upsertGraphLexicalTx(ctx context.Context, tx *sql.Tx, row graphLexicalRow, stamp string) (bool, error) {
	if row.Text == "" {
		return false, nil
	}
	hash := contentHash(row.lexicalText)
	var id int64
	var previous, oldExact, oldTokens string
	err := tx.QueryRowContext(ctx, `SELECT id,content_hash,exact_tokens,fts_tokens FROM graph_lexical
 WHERE dataset_id=? AND target_kind=? AND target_id=?`, row.DatasetID, row.Kind, row.TargetID).Scan(&id, &previous, &oldExact, &oldTokens)
	if errors.Is(err, sql.ErrNoRows) {
		return insertGraphLexicalTx(ctx, tx, row, hash, stamp)
	}
	if err != nil || previous == hash {
		return false, err
	}
	if err := deleteGraphFTSTx(ctx, tx, id, oldExact, oldTokens); err != nil {
		return false, err
	}
	exact, tokens := textindex.TokenizeForIndex(row.lexicalText, "", "")
	_, err = tx.ExecContext(ctx, `UPDATE graph_lexical SET text=?,exact_tokens=?,fts_tokens=?,content_hash=?,updated_at=? WHERE id=?`,
		row.Text, exact, tokens, hash, stamp, id)
	if err != nil {
		return false, err
	}
	err = insertGraphFTSTx(ctx, tx, id, exact, tokens)
	return err == nil, err
}

const timestampLayout = "2006-01-02T15:04:05.000000000Z"

func nowText() string { return time.Now().UTC().Format(timestampLayout) }
func contentHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func truncateRunes(text string, limit int) (string, bool) {
	for offset := range text {
		if limit == 0 {
			return text[:offset], true
		}
		limit--
	}
	return text, false
}
