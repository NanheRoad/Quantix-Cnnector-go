package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"gorm.io/gorm"
	"os"
)

// The token commits with the device rows. The journal precedes the file swap.
const journalPath = ".connector-import.pending"

type importCommit struct {
	Token string `gorm:"primaryKey;size:32"`
}
type localJournal struct {
	Token    string
	Previous []byte
	Missing  bool
}

func beginImport(db *gorm.DB) (string, error) {
	if err := db.AutoMigrate(&importCommit{}); err != nil {
		return "", err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	raw, err := os.ReadFile("quantix.local.json")
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	j := localJournal{hex.EncodeToString(nonce[:]), raw, os.IsNotExist(err)}
	if !j.Missing && !json.Valid(j.Previous) {
		return "", errors.New("本地配置损坏，未执行导入")
	}
	if _, e := os.Lstat(journalPath); !os.IsNotExist(e) {
		return "", errors.New("请重启以完成上一次导入恢复")
	}
	data, err := json.Marshal(j)
	if err != nil {
		return "", err
	}
	return j.Token, writeAtomic(journalPath, data)
}
func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(".", ".connector-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
func RecoverImport(db *gorm.DB) error {
	data, err := os.ReadFile(journalPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var j localJournal
	if json.Unmarshal(data, &j) != nil || len(j.Token) != 32 || (!j.Missing && !json.Valid(j.Previous)) {
		return errors.New("配置恢复记录损坏，请检查 backups")
	}
	var count int64
	if err = db.Model(&importCommit{}).Where("token = ?", j.Token).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		if j.Missing {
			err = os.Remove("quantix.local.json")
			if os.IsNotExist(err) {
				err = nil
			}
		} else {
			err = writeAtomic("quantix.local.json", j.Previous)
		}
		if err != nil {
			return err
		}
	}
	if err = os.Remove(journalPath); err != nil {
		return err
	}
	return db.Delete(&importCommit{}, "token = ?", j.Token).Error
}
