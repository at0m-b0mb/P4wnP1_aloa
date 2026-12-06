//go:build linux
// +build linux

package datastore

import (
	"errors"
	"fmt"
	"github.com/dgraph-io/badger"
	"github.com/dgraph-io/badger/options"
	"os"
	"strings"
	"syscall"
)

/*
https://github.com/dgraph-io/badger --> Apache 2 (compatible)
*/

var (
	ErrCreate = errors.New("Error creating store")
	ErrOpen   = errors.New("Error opening store")
	ErrGet    = errors.New("Error retrieving value from store")
	ErrKeys   = errors.New("Error retrieving keys from store")
	ErrDelete = errors.New("Error deleting value from store")
	ErrPut    = errors.New("Error putting value into store")
	ErrExists = errors.New("Error key exists already")
)

type Store struct {
	Path       string
	Db         *badger.DB
	serializer Serializer
}

func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return true, err
}

func (s *Store) Open(initDbBackupPath string) (err error) {
	badgerOpts := badger.DefaultOptions
	badgerOpts.Dir = s.Path
	badgerOpts.ValueDir = s.Path
	badgerOpts.SyncWrites = true
	badgerOpts.TableLoadingMode = options.FileIO
	badgerOpts.ValueLogLoadingMode = options.FileIO

	// Recover from a partially-written value log instead of refusing to open.
	//
	// This device's NORMAL power-off is being pulled out of a USB port, so an
	// unclean shutdown mid-write is the expected case, not an edge case. With
	// Truncate left at its default of false, badger returns "Value log truncate
	// required to run DB" and REFUSES to open -- which here means the template
	// database never loads and the service cannot start. The device bricks
	// itself on the most ordinary thing an operator does to it.
	//
	// The trade is explicit and worth stating: truncating discards whatever
	// was being written when power was lost. Losing the last in-flight template
	// edit is strictly better than a device that will not boot, and SyncWrites
	// above means everything already acknowledged is on disk.
	badgerOpts.Truncate = true

	// check if DB dir exists
	exists, err := exists(s.Path)
	if err != nil {
		return err
	}

	s.Db, err = badger.Open(badgerOpts)
	if s.serializer == nil {
		s.serializer = NewSerializerProtobuf(false)
	}

	//If the s.Path didn't exist, we have a clean and empty DB at this point and thus restore a initial db
	if !exists {
		err = s.Restore(initDbBackupPath, true)
	}

	return err
}

func (s *Store) Close() {
	// Called from Service.Stop() during shutdown, where Open() may never have
	// succeeded. badger needs this close to flush its value log; skipping it is
	// how recent template edits get lost across a reboot.
	if s == nil || s.Db == nil {
		return
	}
	s.Db.Close()
}

func (s *Store) Clear() (err error) {
	keys, err := s.Keys()
	if err != nil {
		return
	}
	// ToDo: Other transactions could add/delete keys meanwhile, which should be avoided (without locking the functions accessing badger)
	// The error is returned now. It used to be dropped, and Restore clears
	// the live database before copying the backup in: a delete that failed
	// halfway reported success and left a mix of old and restored keys.
	err = s.DeleteMulti(keys)

	//s.Db.DropAll()

	return err
}

// ToDo: Backup and restore could be synchronized to avoid concurrent transactions
func (s *Store) Backup(filePath string) (err error) {
	// O_NOFOLLOW: this runs as root and the caller names the file. Without it
	// a symlink left in the backup directory redirects the write anywhere.
	//
	// 0600, not 0664: the datastore holds every stored template, which
	// includes WiFi pre-shared keys. A world-readable copy of it in a
	// directory served by the device is not a backup, it is a disclosure.
	f, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = s.Db.Backup(f, 0)
	return
}

func (s *Store) Restore(filePath string, replace bool) (err error) {
	fmt.Println("Restoring DB...")

	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	if replace {
		// As backups are version agnostic, we can't replace newer keys or keys deleted in a later version
		// To solve this, replacement is handled like this
		// - the backup is loaded into a temporary DB which hasn't got any (versioned) entries
		// - all keys of the current DB are deleted (deletion has results in a newer version of the key as the one in the backup)
		// - copy over all key-value-pairs of the temporary DB to the current DB via set (updates the version of the key)
		// NOTHING IS DESTROYED UNTIL THE BACKUP IS KNOWN GOOD.
		//
		// This used to Clear() the live database HERE, before anything had so
		// much as opened the backup -- and then discarded the error from
		// tmpDB.Load() and ended in `return nil`. A truncated or corrupt
		// backup therefore wiped every stored template, loadout and reflex and
		// reported success.
		//
		// That is not an exotic input on this device. It is powered off by
		// being pulled out of a USB port, which is exactly how a half-written
		// backup comes to exist -- the same reason badgerOpts.Truncate exists
		// a few lines up in Open().
		//
		// So the order is inverted: load the backup into the temp database,
		// confirm it parsed and actually contains keys, and only then clear.
		// The window where the operator has neither their data nor a usable
		// backup is now empty.

		//create temp db
		fmt.Println("... create temp DB")
		tmpDbDir, err := os.MkdirTemp("/tmp", "badger_backup")
		if err != nil {
			return err
		}
		fmt.Println("... temp DB created")
		defer os.RemoveAll(tmpDbDir)

		fmt.Println("... opening temp DB at", tmpDbDir)
		badgerOpts := badger.DefaultOptions
		badgerOpts.Dir = tmpDbDir
		badgerOpts.ValueDir = tmpDbDir
		badgerOpts.SyncWrites = true
		badgerOpts.TableLoadingMode = options.FileIO
		badgerOpts.ValueLogLoadingMode = options.FileIO
		tmpDB, err := badger.Open(badgerOpts)
		if err != nil {
			fmt.Println("... opening of temp DB failed:", err)
			return err
		}
		defer tmpDB.Close()

		fmt.Println("... loading backup to temp DB")
		// CHECKED -- AND RECOVERED, because checking is not enough.
		//
		// badger's Load() does not return an error on a malformed file: it
		// PANICS. backup.go:129 sizes its read buffer from a length field taken
		// straight out of the file, so a corrupt or truncated backup produces a
		// nonsense length and the runtime stops the goroutine. Discovered by
		// feeding it 43 bytes of plain text, which is how a half-written backup
		// from an unplugged device looks.
		//
		// The HTTP layer has a RecoverHandler, so this would not have ended the
		// process -- but it would have been a 500 with a stack trace instead of
		// "your backup is unreadable", and the recover has to live here anyway
		// for any caller that is not behind that handler.
		if lErr := func() (e error) {
			defer func() {
				if r := recover(); r != nil {
					e = fmt.Errorf("the backup is malformed (badger panicked reading it: %v)", r)
				}
			}()
			return tmpDB.Load(f)
		}(); lErr != nil {
			return fmt.Errorf("the backup could not be read, so nothing was changed: %v", lErr)
		}

		fmt.Println("... retrieving keys of temp DB")
		restoreKeys := make([][]byte, 0)
		err = tmpDB.View(func(txn *badger.Txn) error {
			iterOpts := badger.DefaultIteratorOptions
			iterOpts.PrefetchValues = false
			iter := txn.NewIterator(iterOpts)
			defer iter.Close()
			for iter.Rewind(); iter.Valid(); iter.Next() {
				key := iter.Item().Key()
				fmt.Println("... found key:", string(key))
				resKey := make([]byte, len(key))
				copy(resKey, key)
				restoreKeys = append(restoreKeys, resKey)
			}
			return nil
		})
		if err != nil {
			return err
		}

		keycount := len(restoreKeys)
		fmt.Printf("... found %d keys\n", keycount)

		// A backup with no keys is not a restore, it is a wipe wearing a
		// restore's clothes. badger will happily open a file that parsed into
		// nothing, so this is the last place to catch it before the live data
		// goes.
		if keycount == 0 {
			return errors.New("the backup contains no keys, so nothing was changed -- " +
				"restoring it would simply erase the current database")
		}

		// ONLY NOW is it safe to destroy anything.
		fmt.Println("... backup is readable and non-empty; clearing the current DB")
		if cErr := s.Clear(); cErr != nil {
			return fmt.Errorf("could not clear the current database: %v", cErr)
		}

		txnReadSrc := tmpDB.NewTransaction(false)
		defer txnReadSrc.Discard()

		failed := 0

		fmt.Printf("... restoring %d key-value-pairs\n", keycount)
		for idx, restoreKey := range restoreKeys {
			fmt.Printf("... copy over key %d of %d '%s' ...", idx+1, keycount, string(restoreKey))
			item, err := txnReadSrc.Get(restoreKey)
			if err != nil {
				failed++
				fmt.Println("unreadable in the backup, skipped")
				continue
			}
			if uErr := s.Db.Update(func(txn *badger.Txn) error {
				return item.Value(func(val []byte) error {

					// Ignore keys with empty vals, see https://github.com/dgraph-io/badger/issues/521
					if len(val) > 0 {
						txn.Set(restoreKey, val)
						fmt.Println("added")
					} else {
						fmt.Println("ignored, empty value")
					}
					return nil
				})
			}); uErr != nil {
				failed++
				fmt.Println("write failed:", uErr)
			}
		}

		// Say what actually happened. `return nil` regardless is how a restore
		// that silently dropped half the keys still looked like a success.
		if failed > 0 {
			return fmt.Errorf("restored %d of %d keys; %d could not be written",
				keycount-failed, keycount, failed)
		}
		fmt.Printf("... restored %d of %d keys\n", keycount, keycount)
		return nil

	} else {
		err = s.Db.Load(f)
		return
	}

}

func (s *Store) Put(key string, value interface{}, allowOverwrite bool) (err error) {
	// ToDo: Remove race condition (existence check and value set have to be merged into a single transaction)
	if !allowOverwrite && s.Exists(key) {
		return ErrExists
	}

	// serialize value
	sv, err := s.serializer.Encode(value)
	if err != nil {
		return
	}

	err = s.Db.Update(func(txn *badger.Txn) error {
		err := txn.Set([]byte(key), []byte(sv))
		return err
	})
	if err != nil {
		return ErrPut
	}
	return
}

func (s *Store) Exists(key string) (exists bool) {
	bkey := []byte(key)
	err := s.Db.View(func(txn *badger.Txn) error {
		_, err := txn.Get(bkey)
		if err != nil {
			return ErrGet
		}
		return nil
	})
	if err != nil {
		return false
	}
	return true
}

func (s *Store) Get(key string, target interface{}) (err error) {
	err = s.Db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(key))
		if err != nil {
			return err
		}

		val, err := item.ValueCopy([]byte{})
		if err != nil {
			return err
		}
		return s.serializer.Decode(val, target)
		//fmt.Printf("The answer is: %s\n", val)
		//return nil
	})
	if err != nil {
		return ErrGet
	}
	return
}

func (s *Store) Keys() (keys []string, err error) {
	err = s.Db.View(func(txn *badger.Txn) error {
		iterOpts := badger.DefaultIteratorOptions
		iterOpts.PrefetchValues = false
		iter := txn.NewIterator(iterOpts)
		defer iter.Close()
		for iter.Rewind(); iter.Valid(); iter.Next() {
			key := iter.Item().Key()
			resKey := make([]byte, len(key))
			copy(resKey, key)
			keys = append(keys, string(resKey))

		}
		return nil
	})
	if err != nil {
		return keys, ErrKeys
	}
	return
}

func (s *Store) KeysPrefix(prefix string, trimPrefix bool) (keys []string, err error) {
	bprefix := []byte(prefix)
	err = s.Db.View(func(txn *badger.Txn) error {
		iterOpts := badger.DefaultIteratorOptions
		iterOpts.PrefetchValues = false
		iter := txn.NewIterator(iterOpts)
		defer iter.Close()
		for iter.Seek(bprefix); iter.ValidForPrefix(bprefix); iter.Next() {
			key := iter.Item().Key()
			resKey := make([]byte, len(key))
			copy(resKey, key)
			if trimPrefix {
				s := strings.TrimPrefix(string(resKey), prefix)
				keys = append(keys, s)
			} else {
				keys = append(keys, string(resKey))
			}
		}
		return nil
	})
	if err != nil {
		return keys, ErrKeys
	}
	return
}

func (s *Store) Delete(key string) (err error) {
	err = s.Db.Update(func(txn *badger.Txn) error {

		return txn.Delete([]byte(key))
	})
	if err != nil {
		return ErrDelete
	}
	return
}

func (s *Store) DeleteMulti(keys []string) (err error) {
	txn := s.Db.NewTransaction(true)
	defer func() { txn.Discard() }()

	for _, key := range keys {
		errDel := txn.Delete([]byte(key))
		// Test the DELETE's error. This tested the (always nil) named return
		// instead, so a transaction that grew too big was never split: the
		// first ErrTxnTooBig discarded everything queued so far and failed.
		if errDel == badger.ErrTxnTooBig {
			if errC := txn.Commit(); errC != nil { // commit current transaction
				return ErrDelete
			}
			txn = s.Db.NewTransaction(true)  // replace with new transaction
			errDel = txn.Delete([]byte(key)) // add Delete which produced error to new transaction
		}
		if errDel != nil {
			return ErrDelete
		}
	}
	// A failed commit means nothing was deleted; saying nil here let Clear
	// (and so Restore) carry on as if it had been.
	if errC := txn.Commit(); errC != nil {
		return ErrDelete
	}
	return nil
}

func Open(workPath string, initDbBackupPath string) (store *Store, err error) {
	store = &Store{
		Path: workPath,
	}
	if err = store.Open(initDbBackupPath); err != nil {
		return nil, err
	}
	return
}
