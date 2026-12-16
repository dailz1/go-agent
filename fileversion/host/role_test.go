package host

import (
	"os"
	"strconv"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// authorizedPipe returns the descriptor of a pipe that carries one
// authorization record for the given role.
func authorizedPipe(t *testing.T, role fileversion.Role) int {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() { reader.Close() })
	record, err := fileversion.RoleControlRecord(role)
	if err != nil {
		t.Fatalf("RoleControlRecord: %v", err)
	}
	if _, err := writer.Write(record); err != nil {
		t.Fatalf("the authorization record cannot be written: %v", err)
	}
	writer.Close()
	return int(reader.Fd())
}

// emptyPipe returns the descriptor of a pipe that carries nothing.
func emptyPipe(t *testing.T) int {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() { reader.Close() })
	writer.Close()
	return int(reader.Fd())
}

func TestDispatchRoleWithoutTheMarkerIsAnOrdinaryHost(t *testing.T) {
	t.Setenv(fileversion.EnvRoleMarker, "")
	role, err := DispatchRole()
	if err != nil {
		t.Fatalf("DispatchRole: %v", err)
	}
	if role != "" {
		t.Fatalf("DispatchRole returned the role %q without a marker", role)
	}
}

func TestDispatchRoleNeedsTheControlPipe(t *testing.T) {
	t.Setenv(fileversion.EnvRoleMarker, string(fileversion.RoleWrapper))
	t.Setenv(fileversion.EnvControlFD, "")
	if _, err := DispatchRole(); err == nil {
		t.Fatal("a role without a control pipe was authorized")
	}
}

func TestDispatchRoleRefusesADescriptorThatIsNotAPipe(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "control")
	if err != nil {
		t.Fatalf("os.CreateTemp: %v", err)
	}
	defer file.Close()
	t.Setenv(fileversion.EnvRoleMarker, string(fileversion.RoleWrapper))
	t.Setenv(fileversion.EnvControlFD, strconv.Itoa(int(file.Fd())))
	if _, err := DispatchRole(); err == nil {
		t.Fatal("a control descriptor that is not a pipe was authorized")
	}
}

func TestDispatchRoleAcceptsAnAuthorizedPipe(t *testing.T) {
	fd := authorizedPipe(t, fileversion.RoleWrapper)
	t.Setenv(fileversion.EnvRoleMarker, string(fileversion.RoleWrapper))
	t.Setenv(fileversion.EnvControlFD, strconv.Itoa(fd))
	role, err := DispatchRole()
	if err != nil {
		t.Fatalf("DispatchRole: %v", err)
	}
	if role != fileversion.RoleWrapper {
		t.Fatalf("DispatchRole returned the role %q", role)
	}
}

func TestDispatchRoleRefusesARecordForAnotherRole(t *testing.T) {
	fd := authorizedPipe(t, fileversion.RoleLauncher)
	t.Setenv(fileversion.EnvRoleMarker, string(fileversion.RoleWrapper))
	t.Setenv(fileversion.EnvControlFD, strconv.Itoa(fd))
	if _, err := DispatchRole(); err == nil {
		t.Fatal("a record for another role was authorized")
	}
}

func TestDispatchRoleRefusesAnEmptyPipe(t *testing.T) {
	fd := emptyPipe(t)
	t.Setenv(fileversion.EnvRoleMarker, string(fileversion.RolePayload))
	t.Setenv(fileversion.EnvControlFD, strconv.Itoa(fd))
	if _, err := DispatchRole(); err == nil {
		t.Fatal("an empty control pipe was authorized")
	}
}

func TestDispatchRoleRefusesAnUnknownRole(t *testing.T) {
	t.Setenv(fileversion.EnvRoleMarker, "scribe")
	if _, err := DispatchRole(); err == nil {
		t.Fatal("an unknown role was accepted")
	}
}

func TestDispatchRoleIsOneShot(t *testing.T) {
	fd := authorizedPipe(t, fileversion.RolePayload)
	t.Setenv(fileversion.EnvRoleMarker, string(fileversion.RolePayload))
	t.Setenv(fileversion.EnvControlFD, strconv.Itoa(fd))
	if _, err := DispatchRole(); err != nil {
		t.Fatalf("DispatchRole: %v", err)
	}
	if _, err := DispatchRole(); err == nil {
		t.Fatal("the authorization was accepted twice")
	}
}
