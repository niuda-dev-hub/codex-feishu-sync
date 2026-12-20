package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

type binding struct{ App, Chat, Owner, Thread string }
type request struct{ ID, Text string }
type snapshot struct {
	Binding     binding
	Initialized bool
	Cursor      string
	Seen        map[string]bool
	Queue       []request
	Pending     string // written before turn/start, never automatically retried
	AwaitTurn   string // acknowledged, waiting for terminal history
	Interrupted string
	Private     *privateHistory `json:",omitempty"`
}
type journal struct {
	progress *progressWriter
	snapshot
	dir    string
	lock   *os.File
	cipher cipher.AEAD
}

// A single writer owns the binding, deduplication ledger and FIFO. The key
// is separate from the snapshot. Both files require a private directory.
func openJournal(dir string, b binding) (*journal, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, errors.New("state directory must be private")
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			lock.Close()
		}
	}()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, errors.New("another duplex process is running")
	}
	keyPath := filepath.Join(dir, "key")
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		if _, e := os.Stat(filepath.Join(dir, "state")); !errors.Is(e, os.ErrNotExist) {
			return nil, errors.New("missing state key")
		}
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		if err = atomicWrite(dir, "key", key); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	j := &journal{snapshot: snapshot{Binding: b, Seen: map[string]bool{}}, dir: dir, lock: lock, cipher: aead}
	data, err := os.ReadFile(filepath.Join(dir, "state"))
	if err == nil {
		plain, err := aead.Open(nil, nil, data, nil)
		if err != nil || json.Unmarshal(plain, &j.snapshot) != nil || j.Seen == nil {
			return nil, errors.New("unreadable state, refusing to reset")
		}
		if j.Binding != b {
			return nil, errors.New("binding changed, review existing state before switching")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ok = true
	return j, nil
}

var errPersistence = errors.New("本地状态保存失败，暂停同步")

func (j *journal) save() (err error) {
	defer func() {
		if err != nil {
			err = errors.Join(errPersistence, err)
		}
	}()
	data, err := json.Marshal(j.snapshot)
	if err != nil {
		return err
	}
	return atomicWrite(j.dir, "state", j.cipher.Seal(nil, nil, data, nil))
}
func atomicWrite(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// The group writer owns its lock and publishes snapshots via atomic rename.
// Inspect only its binding without opening a second writer or copying its queue.
func (j *journal) groupThread() (string, error) {
	dir := filepath.Join(filepath.Dir(j.dir), "duplex")
	data, err := os.ReadFile(filepath.Join(dir, "state"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	key, err := os.ReadFile(filepath.Join(dir, "key"))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	cipher, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return "", err
	}
	plain, err := cipher.Open(nil, nil, data, nil)
	var group struct{ Binding binding }
	if err != nil || json.Unmarshal(plain, &group) != nil || group.Binding.Thread == "" {
		return "", errors.New("无法核对群绑定")
	}
	return group.Binding.Thread, nil
}
