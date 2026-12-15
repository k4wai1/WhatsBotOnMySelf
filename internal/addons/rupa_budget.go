package addons

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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

// rupaPrune mantiene el conjunto por debajo del techo duro.
func rupaPrune(db *sql.DB, force bool) (int64, error) {
	dbBytes, stickerBytes, total := rupaUsage(db)
	_ = stickerBytes
	if !force && !rupaNeedPrune(total) {
		return total, nil
	}
	_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	now := time.Now().UnixMilli()
	_, _ = db.Exec(`DELETE FROM rupa_states WHERE expires IS NOT NULL AND expires < ?`, now)
	_, _ = db.Exec(`DELETE FROM rupa_memories WHERE invalid_at IS NOT NULL`)

	var rows *sql.Rows
	var err error
	rows, err = db.Query(`SELECT id,fact FROM rupa_memories WHERE importance<=5 ORDER BY created ASC LIMIT 200`)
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
				rupaAddMemory(db, "", "", summary, 6, nil)
			}
			for _, it := range items {
				_, _ = db.Exec(`DELETE FROM rupa_memories WHERE id=?`, it.id)
			}
		}
	}

	dbBytes, stickerBytes, total = rupaUsage(db)
	if total > rupaPruneStop.Load() {
		_, _ = db.Exec(`DELETE FROM rupa_memories WHERE id IN (
			SELECT id FROM rupa_memories ORDER BY importance ASC, created ASC LIMIT 200)`)
	}
	if total > rupaPruneStop.Load() {
		rupaEvictStickers(db, rupaStickersDir(), rupaPruneStop.Load()-dbBytes)
	}
	_, _ = db.Exec(`VACUUM`)
	dbBytes, stickerBytes, total = rupaUsage(db)
	if total > rupaHardCap.Load() {
		return total, fmt.Errorf("rupa supera el techo de %d MB tras la poda: %d", rupaGetConfig().Tuning.HardLimitMB, total)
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

func rupaSortedMemoryIDs(db *sql.DB) []int64 {
	rows, err := db.Query(`SELECT id FROM rupa_memories ORDER BY importance ASC, created ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}
