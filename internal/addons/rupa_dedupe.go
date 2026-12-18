//go:build rupa

package addons

// rupa_dedupe.go expone la fusión controlada de identidades LID/PN históricas.
// Es solo-dueño: el modo por defecto es dry-run y `apply` exige un backup de
// la DB antes de llamar a rupaMergeIdentityDuplicates.

import (
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"

	"whatsbot-go/internal/core"
	"whatsbot-go/internal/store"
)

type rupaDupPair struct {
	Old       string
	Canonical string
}

var (
	rupaDedupeBackup = rupaBackupDB
	rupaDedupeNow    = time.Now
)

// rupaBackupDB crea un snapshot consistente de la DB junto a ella con
// timestamp (VACUUM INTO), sin tocar el archivo original.
func rupaBackupDB(db *sql.DB) (string, error) {
	if db == nil {
		return "", fmt.Errorf("rupa: db nil")
	}
	src := rupaDBPath()
	dst := fmt.Sprintf("%s.bak-%s", src, rupaDedupeNow().Format("20060102-150405.000"))
	query := `VACUUM INTO '` + strings.ReplaceAll(dst, `'`, `''`) + `'`
	if _, err := db.Exec(query); err != nil {
		return "", err
	}
	return dst, nil
}

// rupaDedupePlan lista identidades duplicadas de rupa_users: filas cuyo JID
// canónico (según el contact store) difiere del guardado. Solo incluye casos
// donde el canónico ya existe o el PN es conocido, para no inventar números.
func rupaDedupePlan(db *sql.DB, st *store.Store) ([]rupaDupPair, error) {
	if db == nil {
		return nil, fmt.Errorf("rupa: db nil")
	}
	rows, err := db.Query(`SELECT jid FROM rupa_users`)
	if err != nil {
		return nil, err
	}
	users := []string{}
	for rows.Next() {
		var jid string
		if rows.Scan(&jid) == nil && strings.TrimSpace(jid) != "" {
			users = append(users, jid)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	sort.Strings(users)

	exists := make(map[string]bool, len(users))
	for _, u := range users {
		exists[u] = true
	}
	pairs := []rupaDupPair{}
	seen := map[string]bool{}
	for _, raw := range users {
		norm, ok := rupaNormalizeUserJIDString(raw)
		if !ok {
			continue
		}
		j, err := types.ParseJID(norm)
		if err != nil {
			continue
		}
		canonical := rupaCanonicalUserJID(nil, st, j).String()
		if canonical == "" || canonical == norm {
			continue
		}
		if !exists[canonical] && rupaLookupPNFromStore(st, j) == "" {
			continue
		}
		key := norm + "\x00" + canonical
		if seen[key] {
			continue
		}
		seen[key] = true
		pairs = append(pairs, rupaDupPair{Old: norm, Canonical: canonical})
	}
	return pairs, nil
}

// rupaHandleDedupe ejecuta el dry-run o la fusión con backup previo.
func rupaHandleDedupe(ctx *core.Context, db *sql.DB, apply bool) error {
	pairs, err := rupaDedupePlan(db, rupaCurrentStore())
	if err != nil {
		slog.Error("❌ [rupa] dedupe: no se pudo planificar", "error", err)
		return ctx.React("❌")
	}
	if len(pairs) == 0 {
		return ctx.SendText("✅ No hay identidades duplicadas que fusionar.")
	}
	if !apply {
		var b strings.Builder
		fmt.Fprintf(&b, "🔍 %d identidad(es) duplicada(s) (dry-run, nada modificado):\n", len(pairs))
		for _, p := range pairs {
			b.WriteString("• " + p.Old + " → " + p.Canonical + "\n")
		}
		b.WriteString("\nUsa `.rupa dedupe apply` para fusionar con backup automático.")
		return ctx.SendText(strings.TrimSpace(b.String()))
	}

	backup, err := rupaDedupeBackup(db)
	if err != nil {
		slog.Error("❌ [rupa] dedupe: backup falló, no se fusiona nada", "error", err)
		return ctx.SendText("❌ No se pudo crear el backup; no se fusionó nada.")
	}
	merged, failed := 0, 0
	for _, p := range pairs {
		if err := rupaMergeIdentityDuplicates(db, p.Old, p.Canonical); err != nil {
			failed++
			slog.Error("❌ [rupa] dedupe: fusión fallida", "old", p.Old, "canonical", p.Canonical, "error", err)
			continue
		}
		merged++
	}
	return ctx.SendText(fmt.Sprintf("✅ Backup: %s\nFusionadas: %d · Fallidas: %d", backup, merged, failed))
}
