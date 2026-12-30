package projectctl

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/spf13/cobra"
)

func pruneRun(cmd *cobra.Command, _ []string) error {
	items, err := projects.List()
	if err != nil {
		return fmt.Errorf("list projects: %w", err)
	}
	yes, _ := cmd.Flags().GetBool("yes")
	data, _ := cmd.Flags().GetBool("data")
	central, kept, problems := projects.PreviewCentralStorePrune(storeBusy)
	centralPaths := make(map[string]bool, len(central))
	var centralBytes int64
	visibleCentral := 0
	for _, candidate := range central {
		centralPaths[candidate.Project.Path] = true
		if !candidate.Removing {
			visibleCentral++
			centralBytes += candidate.Bytes
		}
	}
	ordinary := make([]projects.Project, 0)
	for _, project := range items {
		if !centralPaths[project.Path] && projects.ConfirmedMissing(project) {
			ordinary = append(ordinary, project)
		}
	}
	w := cmd.OutOrStdout()
	if !yes {
		printCentralList(w, central, kept, &problems)
		for _, project := range ordinary {
			writePrunef(w, &problems, "would remove\t%s\n", project.Path)
		}
		count := len(ordinary) + visibleCentral
		hint := ""
		if count > 0 {
			hint = "; run with --yes to remove them"
			if visibleCentral > 0 {
				hint = "; run with --yes --data to remove eligible central stores"
			}
		}
		writePrunef(w, &problems, "would remove %d of %d registrations%s\n", count, len(items), hint)
		return errors.Join(problems...)
	}

	removedCount := 0
	if data {
		printCentralList(w, central, kept, &problems)
		for _, candidate := range central {
			if !candidate.Removing {
				writePrunef(w, &problems, "checking\t%s\n", candidate.StoreDir)
			}
		}
		removed, pruneKept, pruneErr := projects.PruneCentralStores(central, storeBusy)
		for _, reason := range pruneKept {
			writePrunef(w, &problems, "kept\t%s\n", reason)
		}
		if pruneErr != nil {
			problems = append(problems, fmt.Errorf("prune central stores: %w", pruneErr))
		}
		removedCount += len(removed)
		for _, candidate := range removed {
			if !candidate.Removing {
				writePrunef(w, &problems, "removed\t%s\t%s\t%d bytes\n", candidate.MainRoot, candidate.StoreDir, candidate.Bytes)
			}
		}
	} else {
		printCentralList(w, nil, kept, &problems)
		if visibleCentral > 0 {
			writePrunef(w, &problems, "retained\t%d bytes of central project data; use --yes --data to remove eligible stores\n", centralBytes)
		}
	}

	removedOrdinary, ordinaryErr := projects.PruneMissingExcept(centralPaths)
	if ordinaryErr != nil {
		problems = append(problems, fmt.Errorf("prune missing registrations: %w", ordinaryErr))
	}
	removedCount += len(removedOrdinary)
	for _, project := range removedOrdinary {
		writePrunef(w, &problems, "removed\t%s\n", project.Path)
	}
	writePrunef(w, &problems, "removed %d of %d registrations\n", removedCount, len(items))
	return errors.Join(problems...)
}

func printCentralList(w io.Writer, central []projects.CentralStorePrune, kept []string, problems *[]error) {
	visible := 0
	for _, candidate := range central {
		if !candidate.Removing {
			visible++
		}
	}
	if visible > 0 {
		writePrunef(w, problems, "warning: if a project moved, run `rush projects relink <old> <new>` first\n")
	}
	for _, candidate := range central {
		if candidate.Removing {
			continue
		}
		writePrunef(w, problems, "data\t%s\t%d bytes\t%s\t%s\n", candidate.MainRoot, candidate.Bytes, candidate.StoreDir, candidate.Project.LastAccessed.Format(time.RFC3339))
	}
	for _, reason := range kept {
		writePrunef(w, problems, "kept\t%s\n", reason)
	}
}

func writePrunef(w io.Writer, problems *[]error, format string, args ...any) {
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		*problems = append(*problems, fmt.Errorf("write prune output: %w", err))
	}
}
