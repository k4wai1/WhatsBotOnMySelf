package addons

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

func rupaDirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, e := d.Info(); e == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// rupaUsage devuelve bytes de DB (incluye -wal/-shm), stickers y total.
func rupaUsage(db *sql.DB) (int64, int64, int64) {
	dbBytes := int64(0)
	path := rupaDBPath()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if info, err := os.Stat(path + suffix); err == nil {
			dbBytes += info.Size()
		}
	}
	stickerBytes := rupaDirSize(rupaStickersDir())
	return dbBytes, stickerBytes, dbBytes + stickerBytes
}

func rupaNeedPrune(total int64) bool {
	return total >= rupaPruneStart.Load() || total > rupaHardCap.Load()
}

// Hook de presupuesto: se dispara tras insertar memorias o stickers para
// mantener el uso por debajo del techo duro. Es una variable inyectable para
// que los tests puedan observarlo o sustituirlo.
var (
	rupaBudgetMu     sync.Mutex
	rupaBudgetLast   time.Time
	rupaBudgetMinGap = 250 * time.Millisecond
	rupaBudgetHook   = rupaBudgetCheck
	rupaBudgetNow    = time.Now
)

// rupaBudgetCheck comprueba el uso de forma barata y poda cuando hace falta.
// El mutex se usa solo como reserva de corta duración: la poda (I/O, LLM,
// VACUUM) corre FUERA de rupaBudgetMu. Si otra goroutine ya reservó la poda
// reciente, se sale sin bloquear. La reserva se libera con defer y es
// idempotente ante panic.
func rupaBudgetCheck(db *sql.DB) {
	if db == nil {
		return
	}
	_, _, total := rupaUsage(db)
	if !rupaNeedPrune(total) {
		return
	}
	critical := total > rupaHardCap.Load()

	rupaBudgetMu.Lock()
	if !critical && rupaBudgetNow().Sub(rupaBudgetLast) < rupaBudgetMinGap {
		rupaBudgetMu.Unlock()
		return
	}
	if _, _, total = rupaUsage(db); !rupaNeedPrune(total) {
		rupaBudgetMu.Unlock()
		return
	}
	rupaBudgetLast = rupaBudgetNow()
	rupaBudgetMu.Unlock()

	func() {
		defer func() {
			if r := recover(); r != nil {
				slogRupa("panic en poda por presupuesto", fmt.Errorf("%v", r))
			}
		}()
		if _, err := rupaPrune(db, false); err != nil {
			slogRupa("poda por presupuesto", err)
		}
	}()
}

// rupaPrune mantiene el conjunto por debajo del techo duro.
func rupaPrune(db *sql.DB, force bool) (int64, error) {
	_, _, total := rupaUsage(db)
	if !force && !rupaNeedPrune(total) {
		return total, nil
	}

	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		slogRupa("checkpoint", err)
	}
	now := time.Now().UnixMilli()
	if _, err := db.Exec(`DELETE FROM rupa_states WHERE expires IS NOT NULL AND expires < ?`, now); err != nil {
		slogRupa("limpiar estados", err)
	}
	if _, err := db.Exec(`DELETE FROM rupa_memories WHERE invalid_at IS NOT NULL`); err != nil {
		slogRupa("limpiar memorias invalidadas", err)
	}

	rows, err := db.Query(`SELECT id,fact FROM rupa_memories WHERE importance<=5 ORDER BY created ASC LIMIT 200`)
	if err == nil {
		type low struct {
			id   int64
			fact string
		}
		items := []low{}
		for rows.Next() {
			var it low
			if rows.Scan(&it.id, &it.fact) == nil {
				items = append(items, it)
			}
		}
		_ = rows.Close()
		if len(items) > 0 {
			facts := make([]string, 0, len(items))
			for _, it := range items {
				facts = append(facts, it.fact)
			}
			if summary, e := rupaSummarizeMemories(context.Background(), facts); e == nil && summary != "" {
				rupaInsertMemory(db, "", "", summary, 6, nil)
			}
			for _, it := range items {
				if _, e := db.Exec(`DELETE FROM rupa_memories WHERE id=?`, it.id); e != nil {
					slogRupa("borrar memoria resumida", e)
				}
			}
		}
	} else {
		slogRupa("leer memorias para resumir", err)
	}

	dbBytes, _, total := rupaUsage(db)
	if total > rupaPruneStop.Load() {
		if _, err := db.Exec(`DELETE FROM rupa_memories WHERE id IN (
			SELECT id FROM rupa_memories ORDER BY importance ASC, created ASC LIMIT 200)`); err != nil {
			slogRupa("borrar memorias por techo blando", err)
		}
	}
	if _, _, total = rupaUsage(db); total > rupaPruneStop.Load() {
		rupaEvictStickers(db, rupaStickersDir(), rupaPruneStop.Load()-dbBytes)
	}

	hardCap := rupaHardCap.Load()
	_, _, total = rupaUsage(db)
	for total > hardCap {
		before := total
		res, err := db.Exec(`DELETE FROM rupa_memories WHERE id IN (
			SELECT id FROM rupa_memories ORDER BY importance ASC, created ASC LIMIT 200)`)
		if err != nil {
			return total, fmt.Errorf("rupa: borrado de emergencia de memorias: %w", err)
		}
		deleted, _ := res.RowsAffected()
		if deleted == 0 {
			rupaEvictStickers(db, rupaStickersDir(), 0)
		}
		if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			slogRupa("checkpoint de emergencia", err)
		}
		_, _, total = rupaUsage(db)
		if deleted == 0 && total >= before {
			break
		}
	}
	if total > hardCap {
		return total, fmt.Errorf("rupa supera el techo de %d MB tras la poda: %d", hardCap/(1024*1024), total)
	}
	return total, nil
}

func rupaEvictStickers(db *sql.DB, dir string, keepBytes int64) {
	rupaStickerMu.Lock()
	defer rupaStickerMu.Unlock()
	rupaEvictStickersLocked(db, dir, keepBytes)
}

func rupaEvictStickersLocked(db *sql.DB, dir string, keepBytes int64) {
	rows, err := db.Query(`SELECT id,file FROM rupa_stickers ORDER BY uses ASC, id ASC`)
	if err != nil {
		return
	}
	type st struct {
		id   int64
		file string
	}
	all := []st{}
	for rows.Next() {
		var s st
		if rows.Scan(&s.id, &s.file) == nil {
			all = append(all, s)
		}
	}
	_ = rows.Close()

	count := len(all)
	for count > rupaGetConfig().Tuning.MaxStickers && len(all) > 0 {
		old := all[0]
		_ = os.Remove(filepath.Join(dir, filepath.Base(old.file)))
		_, _ = db.Exec(`DELETE FROM rupa_stickers WHERE id=?`, old.id)
		all = all[1:]
		count--
	}
	total := rupaDirSize(dir)
	for total > keepBytes && len(all) > 0 {
		old := all[0]
		_ = os.Remove(filepath.Join(dir, filepath.Base(old.file)))
		_, _ = db.Exec(`DELETE FROM rupa_stickers WHERE id=?`, old.id)
		total = rupaDirSize(dir)
		all = all[1:]
	}
}
