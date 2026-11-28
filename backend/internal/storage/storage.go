package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"fss/internal/config"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrOwnership = errors.New("object ownership could not be proven")
	ErrUnowned   = errors.New("reserved key belongs to an unknown object")
	ErrSpace     = errors.New("storage reserve exhausted")
	keyPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	uuidPattern  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

type Store struct {
	root           *os.Root
	lock           *os.File
	ready          atomic.Bool
	mu             sync.Mutex
	reserved       int64
	reservedInodes uint64
	generation     uint64
	reserveFloor   config.VolumeReserve
}

func RandomKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func RandomUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func Open(path string, options ...config.VolumeReserve) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("storage root must be absolute")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}

	lock, err := root.OpenFile(".writer.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if err = regular(lock); err == nil {
		err = lockVolume(lock)
	}
	if err != nil {
		_ = lock.Close()
		_ = root.Close()
		return nil, err
	}

	reserve := config.DefaultVolumeReserve()
	if len(options) > 0 {
		reserve = options[0]
	}
	return &Store{root: root, lock: lock, reserveFloor: reserve}, nil
}

func (s *Store) Close() error {
	s.ready.Store(false)
	return errors.Join(s.lock.Close(), s.root.Close())
}

func (s *Store) Ready() bool { return s.ready.Load() }

func (s *Store) Bind(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var expected string
	err = tx.QueryRow(ctx, "SELECT volume_id::text FROM fss.storage_identity WHERE singleton").Scan(&expected)
	fresh := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !fresh {
		return err
	}

	marker, readErr := s.readSmall(".volume-id", 64)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	actual := strings.TrimSpace(string(marker))
	if !fresh {
		if !uuidPattern.MatchString(actual) || actual != expected {
			return errors.New("database and storage volume do not match")
		}
	} else {
		dir, err := s.root.Open(".")
		if err != nil {
			return err
		}
		entries, err := dir.ReadDir(-1)
		if err = errors.Join(err, dir.Close()); err != nil {
			return err
		}
		for _, e := range entries {
			if e.Name() != ".writer.lock" && e.Name() != ".volume-id" && e.Name() != ".volume-id.pending" {
				return errors.New("refusing to initialize nonempty unbound storage")
			}
		}

		var count int64
		if err = tx.QueryRow(ctx, "SELECT count(*) FROM fss.file_metadata").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("database has files but no volume identity")
		}

		if err = s.root.Remove(".volume-id.pending"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !uuidPattern.MatchString(actual) {
			actual = RandomUUID()
			f, err := s.root.OpenFile(".volume-id.pending", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = f.WriteString(actual + "\n")
			if err == nil {
				err = f.Sync()
			}
			err = errors.Join(err, f.Close())
			if err != nil {
				return err
			}
			if err = s.root.Rename(".volume-id.pending", ".volume-id"); err != nil {
				return err
			}
		}
		if !uuidPattern.MatchString(actual) {
			return errors.New("invalid volume identity")
		}
		if err = s.syncDir("."); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx,
			"INSERT INTO fss.storage_identity(singleton,volume_id) VALUES(true,$1)",
			actual,
		); err != nil {
			return err
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return err
	}
	s.ready.Store(true)
	return nil
}

func (s *Store) syncDir(name string) error {
	f, err := s.root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(syncDirectory(f), f.Close())
}

func (s *Store) readSmall(name string, max int64) ([]byte, error) {
	f, err := s.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if err = regular(f); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, ErrOwnership
	}
	return b, nil
}

func validate(key, token string) error {
	if !keyPattern.MatchString(key) || !keyPattern.MatchString(token) {
		return ErrOwnership
	}
	return nil
}

func (s *Store) check(key, token string) error {
	if err := validate(key, token); err != nil {
		return err
	}
	st, err := s.root.Lstat(key)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return ErrOwnership
	}
	marker, err := s.readSmall(key+"/.owner-"+token, 0)
	if err != nil {
		return err
	}
	if len(marker) != 0 {
		return ErrOwnership
	}
	return nil
}

func (s *Store) CreateObject(key, token string) error {
	if err := validate(key, token); err != nil {
		return err
	}
	if err := s.root.Mkdir(key, 0700); err != nil {
		return err
	}
	f, err := s.root.OpenFile(key+"/.owner-"+token, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = f.Sync()
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = s.syncDir(key); err != nil {
		return err
	}
	return s.syncDir(".")
}

func (s *Store) CreateData(key, token string) (*os.File, error) {
	if err := s.check(key, token); err != nil {
		return nil, err
	}
	return s.root.OpenFile(key+"/data", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
}

func (s *Store) SyncObject(key, token string) error {
	if err := s.check(key, token); err != nil {
		return err
	}
	return s.syncDir(key)
}

func (s *Store) Read(key, token string) (*os.File, error) {
	return s.openData(key, token, os.O_RDONLY)
}

func (s *Store) OpenData(key, token string) (*os.File, error) {
	return s.openData(key, token, os.O_WRONLY)
}

func (s *Store) openData(key, token string, flag int) (*os.File, error) {
	if err := s.check(key, token); err != nil {
		return nil, err
	}
	st, err := s.root.Lstat(key + "/data")
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, ErrOwnership
	}
	f, err := s.root.OpenFile(key+"/data", flag, 0)
	if err != nil {
		return nil, err
	}
	if err = regular(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (s *Store) RemoveData(key, token string, reserved bool) error {
	err := s.check(key, token)
	if reserved && errors.Is(err, ErrOwnership) {
		return ErrUnowned
	}
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := s.root.Lstat(key); errors.Is(statErr, os.ErrNotExist) {
			return s.syncDir(".")
		}
		if reserved {
			return ErrUnowned
		}
		return ErrOwnership
	}
	if err != nil {
		return err
	}

	dir, err := s.root.Open(key)
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	if err = errors.Join(err, dir.Close()); err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != ".owner-"+token && e.Name() != "data" {
			return ErrOwnership
		}
	}

	if reserved {
		for _, e := range entries {
			if e.Name() == "data" {
				return ErrOwnership
			}
		}
	}
	if err = s.root.Remove(key + "/data"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.syncDir(key)
}

func (s *Store) FinishRemove(key, token string) error {
	if err := validate(key, token); err != nil {
		return err
	}
	st, err := s.root.Lstat(key)
	if errors.Is(err, os.ErrNotExist) {
		return s.syncDir(".")
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return ErrOwnership
	}

	dir, err := s.root.Open(key)
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	if err = errors.Join(err, dir.Close()); err != nil {
		return err
	}
	if len(entries) > 1 {
		return ErrOwnership
	}
	if len(entries) == 1 {
		if entries[0].Name() != ".owner-"+token {
			return ErrOwnership
		}
		if err = s.check(key, token); err != nil {
			return err
		}
		if err = s.root.Remove(key + "/.owner-" + token); err != nil {
			return err
		}
		if err = s.syncDir(key); err != nil {
			return err
		}
	}
	if err = s.root.Remove(key); err != nil {
		return err
	}
	return s.syncDir(".")
}

func (s *Store) Reserve(bytes int64) (func(), error) {
	return s.reserve(bytes, 0)
}

func (s *Store) ReserveObject() (func(), error) { return s.reserve(0, 3) }

type volumeCapacity struct {
	free, total, blockSize int64
	inodes                 uint64
}

func (s *Store) reserve(bytes int64, needInodes uint64) (func(), error) {
	if bytes < 0 {
		return nil, ErrSpace
	}

	for {
		s.mu.Lock()
		generation := s.generation
		s.mu.Unlock()

		space, err := volumeSpace(s.lock)
		if err != nil {
			return nil, err
		}
		percent := s.reserveFloor.Percent
		floor := max(s.reserveFloor.Bytes, space.total/100*percent+space.total%100*percent/100)
		blocks := bytes / space.blockSize
		if bytes%space.blockSize != 0 {
			blocks++
		}
		if needInodes > 0 {
			blocks = 2
		}

		s.mu.Lock()
		if generation != s.generation {
			s.mu.Unlock()
			continue
		}
		available := space.free - floor
		if available < s.reserved || (available-s.reserved)/space.blockSize < blocks ||
			space.inodes < s.reserveFloor.Inodes+s.reservedInodes+needInodes {
			s.mu.Unlock()
			return nil, ErrSpace
		}
		charged := blocks * space.blockSize
		s.reserved += charged
		s.reservedInodes += needInodes
		s.generation++
		s.mu.Unlock()

		var once sync.Once
		return func() {
			once.Do(func() {
				s.mu.Lock()
				s.reserved -= charged
				s.reservedInodes -= needInodes
				s.generation++
				s.mu.Unlock()
			})
		}, nil
	}
}
