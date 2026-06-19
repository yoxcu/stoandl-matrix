//go:build goolm

package main

// Validates that the pure-Go modernc.org/sqlite driver actually runs mautrix's dialect-specific schema
// migrations (the runtime risk flagged when choosing CGO_ENABLED=0). Run: go test -tags goolm ./...

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	_ "modernc.org/sqlite"

	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/sqlstatestore"
)

func TestModerncSchemaUpgrades(t *testing.T) {
	dir := t.TempDir()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "t.db")+
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	db, err := dbutil.NewWithDB(raw, "sqlite3")
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	log := dbutil.ZeroLogger(zerolog.Nop())
	ctx := context.Background()

	ss := sqlstatestore.NewSQLStateStore(db, log, false)
	if err := ss.Upgrade(ctx); err != nil {
		t.Fatalf("state store schema upgrade on modernc: %v", err)
	}

	cs := crypto.NewSQLCryptoStore(db, log, "@me:example.org", "DEVICE", make([]byte, 32))
	if err := cs.DB.Upgrade(ctx); err != nil {
		t.Fatalf("crypto store schema upgrade on modernc: %v", err)
	}
	t.Log("modernc.org/sqlite ran both mautrix schema migrations OK")
}
