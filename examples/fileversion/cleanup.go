package main

// The cleanup commands of the owner.
//
// A commit that would cross the quota of the repository is refused whole,
// and neither the library nor the example deletes anything to make room:
// the owner chooses what goes. The commands read and change the
// repository through a second handle of the storage core, between runs:
// /usage prints the usage, the quota and the versions of every line;
// /estimate vN prints what deleting one version would reclaim; /delete vN
// deletes it under the protection rules, which refuse a line head and a
// named version alike; /sweep reclaims the versions that were deleted
// already. A refused commit names the commands.
//
// The handle is opened between runs and closed before the next prompt:
// the managed run holds the seat while it runs, and the cleanup of the
// owner never competes with a run for the repository.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/dailz1/go-agent/fileversion"
)

// cleanupHelp names the commands the owner runs when the quota is full.
const cleanupHelp = "the repository is at its quota and nothing was deleted; choose what goes: /usage, /estimate vN, /delete vN, /sweep"

// runCleanupCommand handles one line of the owner that starts with a
// slash and reports whether the line was a command.
//
// The handle is the repository between runs; a command that needs it
// and receives none says so instead of guessing.
func runCleanupCommand(ctx context.Context, c *console, handle *fileversion.Store, line string) (bool, error) {
	command, argument, _ := strings.Cut(strings.TrimSpace(line), " ")
	argument = strings.TrimSpace(argument)
	switch command {
	case "/usage":
		if handle == nil {
			c.printf("the repository is not open between runs\n")
			return true, nil
		}
		usage, err := handle.Usage(ctx)
		if err != nil {
			return true, err
		}
		c.printf("usage: %d bytes total, %d live, %d reclaimable; quota %d\n",
			usage.Total, usage.Live, usage.Reclaimable, usage.Quota)
		lines, err := handle.Lines(ctx)
		if err != nil {
			return true, err
		}
		for _, line := range lines {
			entries, err := handle.Timeline(ctx, line.ID)
			if err != nil {
				return true, err
			}
			c.printf("line %s %s:\n", line.ID, line.Name)
			for _, entry := range entries {
				c.printf("  %s\n", entry.Node)
			}
		}
		return true, nil
	case "/estimate":
		return true, estimateDeletion(ctx, c, handle, argument)
	case "/delete":
		return true, deleteVersion(ctx, c, handle, argument)
	case "/sweep":
		if handle == nil {
			c.printf("the repository is not open between runs\n")
			return true, nil
		}
		result, err := handle.Sweep(ctx)
		if err != nil {
			return true, err
		}
		c.printf("swept %d versions, %d bytes back\n", result.Removed, result.Bytes)
		return true, nil
	case "/help", "/?":
		c.printf("commands: /usage, /estimate vN, /delete vN, /sweep, /quit\n")
		return true, nil
	default:
		return false, nil
	}
}

// estimateDeletion prints what deleting one version would reclaim, with
// every refusal the protection rules give.
func estimateDeletion(ctx context.Context, c *console, handle *fileversion.Store, argument string) error {
	if handle == nil {
		c.printf("the repository is not open between runs\n")
		return nil
	}
	node, err := parseVersionRef(argument)
	if err != nil {
		c.printf("%v\n", err)
		return nil
	}
	estimate, err := handle.EstimateDelete(ctx, fileversion.DeleteRequest{Nodes: []fileversion.NodeID{node}})
	if err != nil {
		c.printf("%s: refused: %v\n", node, err)
		return nil
	}
	for _, refusal := range estimate.Refused {
		c.printf("%s: refused: %s\n", node, refusal.Reason)
	}
	c.printf("%s: %d bytes reclaimable\n", node, estimate.Reclaimable)
	return nil
}

// deleteVersion deletes one version under the protection rules.
//
// The rules refuse a line head and a named version. A named version is
// deleted only when the caller selects it explicitly, and the example
// offers no such selection: the owner deletes by number alone, and the
// refusal of a named version is the rule the owner reads.
func deleteVersion(ctx context.Context, c *console, handle *fileversion.Store, argument string) error {
	if handle == nil {
		c.printf("the repository is not open between runs\n")
		return nil
	}
	node, err := parseVersionRef(argument)
	if err != nil {
		c.printf("%v\n", err)
		return nil
	}
	result, err := handle.Delete(ctx, "owner:delete:"+node.String(), fileversion.DeleteRequest{
		Nodes: []fileversion.NodeID{node},
	})
	if err != nil {
		c.printf("%s: refused: %v\n", node, err)
		return nil
	}
	c.printf("deleted %s, %d bytes reclaimable; run /sweep to reclaim them\n", node, result.Reclaimable)
	return nil
}

// parseVersionRef reads the display form of one version: "vN".
func parseVersionRef(text string) (fileversion.NodeID, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(text), "v")
	value, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil || trimmed == "" {
		return 0, fmt.Errorf("the version %q is no version number such as v7", text)
	}
	return fileversion.NodeID(value), nil
}
