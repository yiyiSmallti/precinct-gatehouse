package subscription

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"

	"github.com/zalando/go-keyring"
)

// Vault uses the OS keyring on a desktop. A headless organization gateway
// uses its own encrypted records, separate from generic provider keys.
type Vault struct {
	org bool
	db  *sql.DB
	key []byte
}

func Storage(org bool, db *sql.DB, userKey []byte) Vault {
	if !org {
		return Vault{}
	}
	return Vault{org: true, db: db, key: userKey}
}

func (v Vault) aead() (cipher.AEAD, error) {
	if len(v.key) < 32 || v.db == nil {
		return nil, errors.New("组织订阅存储不可用")
	}
	h := hmac.New(sha256.New, v.key)
	h.Write([]byte(service + "/org/v1"))
	block, err := aes.NewCipher(h.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}
func (v Vault) read(name string) (string, error) {
	if !v.org {
		return keyring.Get(service, name)
	}
	a, err := v.aead()
	if err != nil {
		return "", err
	}
	var data []byte
	err = v.db.QueryRow("SELECT v FROM settings WHERE k=?", service+"/"+name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", keyring.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	plain, err := a.Open(nil, nil, data, []byte(name))
	return string(plain), err
}
func (v Vault) write(name, value string) error {
	if !v.org {
		return keyring.Set(service, name, value)
	}
	a, err := v.aead()
	if err != nil {
		return err
	}
	data := a.Seal(nil, nil, []byte(value), []byte(name))
	_, err = v.db.Exec("INSERT INTO settings(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", service+"/"+name, data)
	return err
}
func (v Vault) Forget(id string) error {
	lock.Lock()
	defer lock.Unlock()
	if !v.org {
		return keyring.Delete(service, "account-"+id)
	}
	if _, err := v.aead(); err != nil {
		return err
	}
	_, err := v.db.Exec("DELETE FROM settings WHERE k=?", service+"/account-"+id)
	return err
}
