package server

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// HEAD names the committed prefix. A crash before rename can leave a tail,
// never a half-visible admission. Overwrite only that uncommitted tail.
const (
	logName     = "digdag-go-v1.log"
	headName    = "digdag-go-v1.head"
	pendingName = "digdag-go-v1.pending"
)

type directory struct {
	dir, log *os.File
	offset   int64
}

// Both local formats lock the directory before inspecting or initializing it.
func lockDirectory(path string, create bool) (*os.File, error) {
	path = filepath.Clean(path)
	if create {
		if err := os.MkdirAll(path, 0700); err != nil {
			return nil, err
		}
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if !create && os.IsNotExist(err) {
			return nil, errStoreUninitialized
		}
		return nil, err
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, errors.New("cannot lock Go database directory; use one server per store")
	}
	return dir, nil
}

func openDirectory(path string) (storage, error) {
	dir, err := lockDirectory(path, true)
	if err != nil {
		return nil, err
	}
	d := &directory{dir: dir}
	if err := d.open(); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *directory) open() error {
	entries, err := d.dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || e.Name() != logName && e.Name() != headName && e.Name() != pendingName {
			return errHistory
		}
	}
	flags := os.O_RDWR | syscall.O_NOFOLLOW
	if len(entries) == 0 {
		flags |= os.O_CREATE | os.O_EXCL
	}
	d.log, err = os.OpenFile(filepath.Join(d.dir.Name(), logName), flags, 0600)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		if err := d.log.Sync(); err != nil {
			return err
		}
		return d.publish()
	}
	head, err := os.ReadFile(filepath.Join(d.dir.Name(), headName))
	if err != nil || len(head) != 8+sha256.Size {
		return errHistory
	}
	h := sha256.Sum256(head[:8])
	d.offset = int64(binary.BigEndian.Uint64(head))
	info, err := d.log.Stat()
	if err != nil || d.offset < 0 || d.offset > info.Size() || !bytes.Equal(head[8:], h[:]) {
		return errHistory
	}
	return nil
}

func (d *directory) replay(apply func([]byte) error) error {
	r := bufio.NewReader(io.NewSectionReader(d.log, 0, d.offset))
	var data []byte
	for left := d.offset; left > 0; {
		var size int64
		if binary.Read(r, binary.BigEndian, &size) != nil || size <= 0 || size > left-8 {
			return errHistory
		}
		if size > int64(cap(data)) {
			data = make([]byte, size)
		}
		data = data[:size]
		if _, err := io.ReadFull(r, data); err != nil {
			return errHistory
		}
		if err := apply(data); err != nil {
			return err
		}
		left -= 8 + size
	}
	return nil
}

func (d *directory) append(_ int64, data []byte) error {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(data)))
	if _, err := d.log.WriteAt(length[:], d.offset); err != nil {
		return err
	}
	if _, err := d.log.WriteAt(data, d.offset+8); err != nil {
		return err
	}
	if err := d.log.Sync(); err != nil {
		return err
	}
	d.offset += 8 + int64(len(data))
	return d.publish()
}

func (d *directory) publish() error {
	path := filepath.Join(d.dir.Name(), pendingName)
	// Never truncate a link left at the temporary name.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	var b [8 + sha256.Size]byte
	binary.BigEndian.PutUint64(b[:], uint64(d.offset))
	h := sha256.Sum256(b[:8])
	copy(b[8:], h[:])
	_, err = f.Write(b[:])
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Rename(path, filepath.Join(d.dir.Name(), headName)); err != nil {
		return err
	}
	return d.dir.Sync()
}

func (d *directory) Close() error {
	if d.log != nil {
		d.log.Close()
	}
	return unlockDirectory(d.dir)
}

func unlockDirectory(dir *os.File) error {
	// A concurrent fork can hold another reference until exec. After the
	// log is closed, don't make a new writer wait for that child to exec.
	err := syscall.Flock(int(dir.Fd()), syscall.LOCK_UN)
	return errors.Join(err, dir.Close())
}
