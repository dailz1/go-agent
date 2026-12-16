package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
)

// load reads the thread file, repairing a torn final line (durably) and
// failing loudly on structural corruption, duplicate record IDs, sequence
// gaps, or unsupported schema versions.
func (th *jsonlThread) load() error {
	records, err := readValidPrefix(th.path)
	if err != nil {
		// Only an absent log at the initial read is a fresh thread.
		// Errors from repairing a log already read carry repair context.
		if os.IsNotExist(err) {
			return nil // fresh thread; file is created on first append
		}
		return err
	}
	th.records = records
	return nil
}

func readValidPrefix(path string) ([]Record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, err // ReadFile's PathError already wraps fs.ErrNotExist.
		}
		return nil, fmt.Errorf("store: read log: %w", err)
	}

	var records []Record
	seen := make(map[string]struct{})
	var complete int // bytes of the valid prefix, including trailing newlines
	for len(data) > complete {
		end := bytes.IndexByte(data[complete:], '\n')
		if end < 0 {
			// Torn final line: no trailing newline. Truncate the file to the
			// valid prefix and sync, so the repair itself survives a crash.
			if err := truncateAndSync(path, int64(complete)); err != nil {
				return nil, err
			}
			break
		}
		line := data[complete : complete+end]
		complete += end + 1
		if len(bytes.TrimSpace(line)) == 0 {
			return nil, fmt.Errorf("%w: blank line at byte %d", ErrCorruptLog, complete)
		}
		var r Record
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("%w: invalid record at byte %d: %v", ErrCorruptLog, complete, err)
		}
		if r.Schema > SchemaV5 || (r.Kind == KindRunCancelled && r.Schema != SchemaV2) {
			return nil, ErrUnsupportedSchema
		}
		if r.Schema == SchemaV5 && r.Kind != KindRoundDeclared &&
			r.Kind != KindAgentEvent && r.Kind != KindCheckpoint {
			return nil, ErrUnsupportedSchema
		}
		if r.Schema == SchemaV4 && r.Kind != KindCheckpoint &&
			r.Kind != KindContextRecovery && r.Kind != KindHistoryReplaced {
			return nil, ErrUnsupportedSchema
		}
		if (r.Kind == KindContextRecovery || r.Kind == KindHistoryReplaced) && r.Schema != SchemaV4 {
			return nil, ErrUnsupportedSchema
		}
		if r.Schema < 1 || r.ID == "" {
			return nil, fmt.Errorf("%w: structurally invalid record at byte %d", ErrCorruptLog, complete)
		}
		if _, dup := seen[r.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate record id %q at byte %d", ErrCorruptLog, r.ID, complete)
		}
		seen[r.ID] = struct{}{}
		if (r.Kind == KindCheckpoint || r.Kind == KindContextRecovery || r.Kind == KindHistoryReplaced) && len(r.Payload) == 0 {
			return nil, fmt.Errorf("%w: %s without payload at byte %d", ErrCorruptLog, r.Kind, complete)
		}
		records = append(records, r)
	}
	for i, r := range records {
		if r.Seq != int64(i) {
			return nil, fmt.Errorf("%w: sequence %d at position %d", ErrCorruptLog, r.Seq, i)
		}
	}
	return records, nil
}

// truncateAndSync durably repairs a torn tail: the size change is synced
// before the repair is considered done.
func truncateAndSync(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("store: repair torn tail: %w", err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		return fmt.Errorf("store: repair torn tail: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("store: sync repaired tail: %w", err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("store: sync directory: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("store: sync directory: %w", err)
	}
	return nil
}
