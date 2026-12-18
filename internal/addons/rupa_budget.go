//go:build rupa

package addons

import (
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
		if _, err := rupaMaintainStorage(db, false); err != nil {
			slogRupa("poda por presupuesto", err)
		}
	}()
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
