package hooks

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestAgyBTWParentFromConversationStore(t *testing.T) {
	const parent = "11111111-2222-4333-8444-555555555555"
	const child = "66666666-7777-4888-8999-aaaaaaaaaaaa"
	root := t.TempDir()
	transcript := writeBrainTranscript(t, filepath.Join(root, "brain"), child,
		`{"step_index":571,"type":"USER_INPUT","source":"USER_EXPLICIT","content":"汇报进度"}`)
	request := object{"conversationId": child, "transcriptPath": transcript}
	if err := os.Mkdir(filepath.Join(root, "conversations"), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "conversations", child+".db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE trajectory_meta(cascade_id TEXT, trajectory_type INTEGER);
		 CREATE TABLE parent_references(idx INTEGER PRIMARY KEY, data BLOB)`); err != nil {
		t.Fatal(err)
	}
	ref := []byte("\x0a\x24" + child + "\x10\xb9\x04\x18\x04\x20\x84\x01\x28\x02\x32\x24" + parent)
	if _, err := db.Exec("INSERT INTO parent_references VALUES(0,?)", ref); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO trajectory_meta VALUES(?,22)", child); err != nil {
		t.Fatal(err)
	}
	check := func(wantID, wantRole string) {
		t.Helper()
		id, role, err := resolveAntigravityParent(request)
		if err != nil || id != wantID || role != wantRole {
			t.Fatalf("parent=%q role=%q err=%v", id, role, err)
		}
	}
	check("antigravity-"+parent, "btw")
	request["parentConversationId"] = parent
	check("antigravity-"+parent, "btw")
	delete(request, "parentConversationId")
	if _, err := db.Exec("UPDATE trajectory_meta SET trajectory_type=4"); err != nil {
		t.Fatal(err)
	}
	check("", "")
	if _, err := db.Exec("UPDATE trajectory_meta SET trajectory_type=22"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{ref[:len(ref)-1], []byte("\x28\x01\x32\x24" + parent), []byte("\x28\x02\x32\x24" + child)} {
		if _, err := db.Exec("UPDATE parent_references SET data=?", bad); err != nil {
			t.Fatal(err)
		}
		check("", "")
	}
}
