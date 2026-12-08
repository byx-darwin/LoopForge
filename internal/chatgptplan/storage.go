package chatgptplan

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func (s *Service) hostID(ctx context.Context) (string, error) {
	lock, err := s.lock(ctx, "host")
	if err != nil {
		return "", err
	}
	defer lock.Close()
	path := filepath.Join(s.root, "host-id")
	value, err := os.ReadFile(path)
	if err == nil {
		return string(value), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		return "", err
	}
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	raw := hex.EncodeToString(id[:])
	host := "urn:uuid:" + raw[:8] + "-" + raw[8:12] + "-" + raw[12:16] + "-" + raw[16:20] + "-" + raw[20:]
	return host, atomicStore(path, []byte(host))
}

func (s *Service) lock(ctx context.Context, name string) (*os.File, error) {
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.root, name+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			break
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(30 * time.Millisecond):
		}
	}
	f.Close()
	return nil, err
}

func (s *Service) load(owner int64) (record, error) {
	var r record
	key := strconv.FormatInt(owner, 10)
	raw, err := os.ReadFile(filepath.Join(s.root, key+".grant"))
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	raw, err = s.keyring.Open(string(raw), "chatgpt-plan:"+key)
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(raw, &r)
	return r, err
}

func (s *Service) save(owner int64, r record) error {
	key := strconv.FormatInt(owner, 10)
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	sealed, err := s.keyring.Seal(raw, "chatgpt-plan:"+key)
	if err != nil {
		return err
	}
	return atomicStore(filepath.Join(s.root, key+".grant"), []byte(sealed))
}

func (s *Service) update(ctx context.Context, owner int64, edit func(*record) error) error {
	lock, err := s.lock(ctx, strconv.FormatInt(owner, 10))
	if err != nil {
		return err
	}
	defer lock.Close()
	r, err := s.load(owner)
	if err != nil {
		return err
	}
	if err = edit(&r); err != nil {
		return err
	}
	return s.save(owner, r)
}

func atomicStore(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	err = errors.Join(writeErr, tmp.Sync(), tmp.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
