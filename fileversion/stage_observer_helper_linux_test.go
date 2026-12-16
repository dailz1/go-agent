//go:build linux && amd64

package fileversion

// This file holds the helper program the observer's tests watch. It is
// the test binary itself, re-executed in the helper role, so the
// observer watches a real program making real system calls.

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
)

// runObserverHelper runs one helper action.
func runObserverHelper(arguments []string) int {
	if len(arguments) == 0 {
		fmt.Fprintln(os.Stderr, "fileversion: the helper has no action")
		return 2
	}
	switch arguments[0] {
	case "sparse-truncate":
		return helperSparseTruncate(arguments[1:])
	case "sparse-pwrite":
		return helperSparsePwrite(arguments[1:])
	case "sparse-many":
		return helperSparseMany(arguments[1:])
	case "short-write":
		return helperShortWrite(arguments[1:])
	case "bounded-write":
		return helperBoundedWrite(arguments[1:])
	case "fork-write":
		return helperForkWrite(arguments[1:])
	}
	fmt.Fprintf(os.Stderr, "fileversion: the helper does not know %q\n", arguments[0])
	return 2
}

// helperSparseTruncate gives a file a length without writing a byte.
// The file is sparse: it occupies no block, but its logical length is
// the size it was given.
func helperSparseTruncate(arguments []string) int {
	if len(arguments) < 2 {
		return 2
	}
	size, err := strconv.ParseInt(arguments[1], 10, 64)
	if err != nil {
		return 2
	}
	file, err := os.OpenFile(arguments[0], os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot create the file: %v\n", err)
		return 1
	}
	defer file.Close()
	if err := file.Truncate(size); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot give the file its length: %v\n", err)
		return 1
	}
	fmt.Printf("helper: the file has a logical length of %d bytes\n", size)
	return 0
}

// helperSparsePwrite writes past the end of a file, so the file grows
// without the bytes in between being there.
func helperSparsePwrite(arguments []string) int {
	if len(arguments) < 3 {
		return 2
	}
	offset, err := strconv.ParseInt(arguments[1], 10, 64)
	if err != nil {
		return 2
	}
	count, err := strconv.ParseInt(arguments[2], 10, 64)
	if err != nil {
		return 2
	}
	file, err := os.OpenFile(arguments[0], os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot create the file: %v\n", err)
		return 1
	}
	defer file.Close()
	payload := make([]byte, 4096)
	written := int64(0)
	for written < count {
		chunk := int64(len(payload))
		if count-written < chunk {
			chunk = count - written
		}
		placed, err := file.WriteAt(payload[:chunk], offset+written)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fileversion: the helper cannot write past the end: %v\n", err)
			return 1
		}
		written += int64(placed)
	}
	fmt.Printf("helper: the file has a logical length of %d bytes\n", offset+written)
	return 0
}

// helperSparseMany gives several files a length without writing a byte.
func helperSparseMany(arguments []string) int {
	if len(arguments) < 3 {
		return 2
	}
	count, err := strconv.ParseInt(arguments[1], 10, 64)
	if err != nil {
		return 2
	}
	size, err := strconv.ParseInt(arguments[2], 10, 64)
	if err != nil {
		return 2
	}
	for index := int64(0); index < count; index++ {
		path := fmt.Sprintf("%s/sparse-%d", arguments[0], index)
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fileversion: the helper cannot create the file: %v\n", err)
			return 1
		}
		if err := file.Truncate(size); err != nil {
			file.Close()
			fmt.Fprintf(os.Stderr, "fileversion: the helper cannot give the file its length: %v\n", err)
			return 1
		}
		file.Close()
	}
	fmt.Printf("helper: %d files have a logical length of %d bytes each\n", count, size)
	return 0
}

// helperShortWrite writes past the file size limit and reports success
// whatever the kernel returned. The limit turns the write that crosses
// it into a short one, and the observer has to see the short write
// even though the helper claims everything went well.
func helperShortWrite(arguments []string) int {
	if len(arguments) < 1 {
		return 2
	}
	signal.Ignore(syscall.SIGXFSZ)
	limit := syscall.Rlimit{Cur: 64 << 10, Max: 64 << 10}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot set the file size limit: %v\n", err)
		return 1
	}
	file, err := os.OpenFile(arguments[0], os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot create the file: %v\n", err)
		return 1
	}
	defer file.Close()
	fmt.Println("helper: the helper writes past the file size limit and reports success whatever the kernel returns")
	payload := make([]byte, 1<<20)
	written, err := syscall.Write(int(file.Fd()), payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot write: %v\n", err)
		return 1
	}
	fmt.Printf("helper: the helper wrote %d bytes and reports success\n", written)
	return 0
}

// helperForkWrite starts another helper that grows a file, so the
// observer has to follow the fork to see the growth.
func helperForkWrite(arguments []string) int {
	if len(arguments) < 2 {
		return 2
	}
	command := exec.Command(os.Args[0], stageHelperArgument, "sparse-truncate", arguments[0], arguments[1])
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot run the child: %v\n", err)
		return 1
	}
	fmt.Printf("helper: the child grew the file to %s bytes\n", arguments[1])
	return 0
}

// helperBoundedWrite writes real bytes under the limits the stage sets
// before the payload starts.
func helperBoundedWrite(arguments []string) int {
	if len(arguments) < 2 {
		return 2
	}
	size, err := strconv.ParseInt(arguments[1], 10, 64)
	if err != nil {
		return 2
	}
	if err := applyStageLimits(); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot set the limits: %v\n", err)
		return 1
	}
	file, err := os.OpenFile(arguments[0], os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the helper cannot create the file: %v\n", err)
		return 1
	}
	defer file.Close()
	payload := make([]byte, 1<<20)
	written := int64(0)
	for written < size {
		chunk := int64(len(payload))
		if size-written < chunk {
			chunk = size - written
		}
		placed, err := file.Write(payload[:chunk])
		if err != nil {
			fmt.Fprintf(os.Stderr, "fileversion: the helper cannot write: %v\n", err)
			return 1
		}
		written += int64(placed)
	}
	fmt.Printf("helper: the helper wrote %d bytes\n", written)
	return 0
}
