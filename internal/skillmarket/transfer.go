package skillmarket

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/skillmarketv2"
	bolt "go.etcd.io/bbolt"
)

// TransferSource carries only product resources. Conversation records, prior
// tool approvals, in-flight intents and credentials are outside this format.
type TransferSource struct {
	ID       string      `json:"id"`
	Plugin   string      `json:"plugin"`
	Origin   wire.Origin `json:"origin"`
	Version  string      `json:"version"`
	Digest   string      `json:"digest"`
	Filename string      `json:"filename,omitempty"`
	Data     []byte      `json:"data,omitempty"`
}

func TransferInventory(host, market string) ([]TransferSource, error) {
	path := filepath.Join(host, "skill-market-v2", "state.db")
	if exact, err := filepath.EvalSymlinks(path); err != nil || exact != path {
		return nil, errors.New("original Skill registry unavailable")
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var entries []entry
	err = db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("entries"))
		p := tx.Bucket([]byte("pending"))
		if b == nil || p == nil || p.Stats().KeyN != 0 {
			return errors.New("Skill registry not settled")
		}
		return b.ForEach(func(_, value []byte) error {
			var e entry
			if json.Unmarshal(value, &e) != nil || e.ActiveOperation != "" {
				return errors.New("Skill resource not settled")
			}
			if e.Listed || e.Origin == wire.OriginUser {
				entries = append(entries, e)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	result := make([]TransferSource, 0, len(entries))
	for _, e := range entries {
		source := e.Selected
		out := TransferSource{ID: e.ID, Plugin: e.pluginID(), Origin: e.Origin, Version: source.ContentVersion, Digest: source.ContentSha256}
		if e.Origin == wire.OriginUser {
			dir := filepath.Join(market, "user", "sources", source.PluginName, source.SourceRevision, "skills", "main")
			if canon, err := filepath.EvalSymlinks(dir); err != nil || canon != dir {
				return nil, errors.New("user Skill source unavailable")
			}
			files, err := readVerifiedFiles(dir, source)
			if err != nil {
				return nil, err
			}
			var dst bytes.Buffer
			writer := zip.NewWriter(&dst)
			var names []string
			for name := range files {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				f, err := writer.Create(name)
				if err != nil {
					return nil, err
				}
				if _, err = f.Write(files[name]); err != nil {
					return nil, err
				}
			}
			if err = writer.Close(); err != nil {
				return nil, err
			}
			out.Data = dst.Bytes()
			out.Filename = source.DisplayName + ".zip"
			if _, err = ParseImport(out.Filename, out.Data); err != nil {
				return nil, err
			}
		}
		result = append(result, out)
	}
	return result, nil
}

func WriteTransferInventory(path string, data []TransferSource) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
