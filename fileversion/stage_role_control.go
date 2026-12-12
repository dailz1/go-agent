package fileversion

import (
	"fmt"
	"io"
)

// The private control pipe's wire format. The launcher writes exactly
// one record into the pipe and closes it; the re-executed host reads
// exactly one record and closes the pipe. A second read finds it closed,
// so the authorization cannot be replayed.
const (
	roleControlMagic      = "FVHOSTC1"
	roleControlRecordLen  = 16
	roleControlCodeOffset = len(roleControlMagic)
)

// The role codes carried by a control record.
const (
	roleCodeLauncher = 1
	roleCodeWrapper  = 2
	roleCodePayload  = 3
)

// RoleControlRecord returns the authorization record for a role. The
// launcher writes it once into the private control pipe.
func RoleControlRecord(role Role) ([]byte, error) {
	code, ok := roleCode(role)
	if !ok {
		return nil, fmt.Errorf("%w: unknown re-exec role %q", ErrInvalid, role)
	}
	record := make([]byte, roleControlRecordLen)
	copy(record, roleControlMagic)
	record[roleControlCodeOffset] = code
	return record, nil
}

// VerifyRoleControlRecord checks an authorization record against the
// role it must authorize. A malformed record and a record for another
// role are both refused.
func VerifyRoleControlRecord(record []byte, role Role) error {
	if len(record) != roleControlRecordLen {
		return fmt.Errorf("%w: the control record has %d bytes, want %d", ErrInvalid, len(record), roleControlRecordLen)
	}
	if string(record[:roleControlCodeOffset]) != roleControlMagic {
		return fmt.Errorf("%w: the control record is malformed", ErrInvalid)
	}
	want, ok := roleCode(role)
	if !ok {
		return fmt.Errorf("%w: unknown re-exec role %q", ErrInvalid, role)
	}
	if record[roleControlCodeOffset] != want {
		return fmt.Errorf("%w: the control record authorizes another role", ErrInvalid)
	}
	return nil
}

// ReadRoleControlRecord reads exactly one authorization record from a
// reader and checks it against the role it must authorize. It reads no
// more than the record: the control pipe carries one record and nothing
// else.
func ReadRoleControlRecord(r io.Reader, role Role) error {
	record := make([]byte, roleControlRecordLen)
	if _, err := io.ReadFull(r, record); err != nil {
		return fmt.Errorf("%w: the control pipe delivered no authorization: %v", ErrInvalid, err)
	}
	return VerifyRoleControlRecord(record, role)
}

// roleCode returns the wire code of a role.
func roleCode(role Role) (byte, bool) {
	switch role {
	case RoleLauncher:
		return roleCodeLauncher, true
	case RoleWrapper:
		return roleCodeWrapper, true
	case RolePayload:
		return roleCodePayload, true
	default:
		return 0, false
	}
}
