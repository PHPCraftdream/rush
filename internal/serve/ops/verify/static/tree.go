package verifystatic

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const PlanningLineLimit = 880

type TreeFile struct {
	Path      string `json:"path"`
	Lines     int    `json:"lines"`
	Margin    int    `json:"margin"`
	Generated bool   `json:"generated"`
}

type TreeAllowance struct {
	Limit     int    `json:"limit"`
	Current   int    `json:"current"`
	Recorded  *int   `json:"recorded,omitempty"`
	State     string `json:"state"`
	Remaining int    `json:"remaining_slots"`
}

type Tree struct {
	Directory            string        `json:"directory"`
	Membership           string        `json:"membership"`
	Contents             string        `json:"contents"`
	Untracked            string        `json:"untracked"`
	Sources              TreeAllowance `json:"direct_sources"`
	Files                TreeAllowance `json:"direct_files_including_tests"`
	ChildCodeDirectories TreeAllowance `json:"child_code_directories"`
	EntryDebt            int           `json:"entry_excess"`
	EntryRecorded        *int          `json:"entry_allowance,omitempty"`
	EntryState           string        `json:"entry_ratchet_state"`
	FileDebt             int           `json:"file_debt"`
	FileState            string        `json:"file_ratchet_state"`
	PlanningLineLimit    int           `json:"planning_line_limit"`
	FilesByLineCount     []TreeFile    `json:"files"`
}

// InspectTree inventories only the supplied git index paths. It reads working-tree
// contents for those paths but never scans the directory tree.
func InspectTree(root, target string, paths []string) (Tree, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return Tree{}, fmt.Errorf("invalid repository root: %w", err)
	}
	targetAbs, err := filepath.Abs(filepath.Join(rootAbs, filepath.FromSlash(target)))
	if err != nil {
		return Tree{}, fmt.Errorf("invalid target: %w", err)
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return Tree{}, fmt.Errorf("target is outside repository")
	}
	info, err := os.Stat(targetAbs)
	if err != nil || !info.IsDir() {
		return Tree{}, fmt.Errorf("target is missing or not a directory")
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		return Tree{}, fmt.Errorf("repository root is not a directory-capacity target")
	}
	displayRel := rel
	entries, err := readTreeAllowance(rootAbs, "dir_entries_allowlist.txt")
	if err != nil {
		return Tree{}, err
	}
	fileAllow, err := readTreeAllowance(rootAbs, "dir_files_allowlist.txt")
	if err != nil {
		return Tree{}, err
	}

	tree := Tree{Directory: displayRel, Membership: "git ls-files index", Contents: "working-tree bytes for indexed paths", Untracked: "excluded; require headroom if later tracked", PlanningLineLimit: PlanningLineLimit}
	files := make([]TreeFile, 0)
	children := make(map[string]bool)
	sources, directFiles := 0, 0
	prefix := rel
	if prefix != "" {
		prefix += "/"
	}
	for _, p := range paths {
		if !isTreeSource(p) || (rel != "" && !strings.HasPrefix(p, prefix)) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(rootAbs, filepath.FromSlash(p)))
		if err != nil {
			return Tree{}, fmt.Errorf("cannot read tracked file %q: %w", p, err)
		}
		files = append(files, TreeFile{Path: p, Lines: lineCount(b), Margin: PlanningLineLimit - lineCount(b), Generated: generatedFirstTen(b)})
		if pathIgnored(p) {
			continue
		}
		relPath := strings.TrimPrefix(p, prefix)
		parts := strings.Split(relPath, "/")
		if len(parts) > 1 {
			child := parts[0]
			if child != "testdata" && child != "node_modules" && child != "dist" {
				children[child] = true
			}
			continue
		}
		if generatedFirstTen(b) {
			continue
		}
		directFiles++
		if !treeTest(p) {
			sources++
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	childCount := len(children)
	entryDebt := max(0, sources-10) + max(0, childCount-10)
	entryRecorded, entryListed := entries[rel]
	fileRecorded, fileListed := fileAllow[rel]
	tree.Sources = TreeAllowance{Limit: 10, Current: sources, Remaining: max(0, 10-sources), State: "capacity"}
	tree.Files = treeAllowance(directFiles, 21, fileRecorded, fileListed)
	tree.ChildCodeDirectories = TreeAllowance{Limit: 10, Current: childCount, Remaining: max(0, 10-childCount), State: "capacity"}
	tree.EntryDebt, tree.FileDebt = entryDebt, max(0, directFiles-21)
	tree.EntryState = ratchetState(entryDebt, entryRecorded, entryListed)
	tree.FileState = tree.Files.State
	if entryListed {
		tree.EntryRecorded = &entryRecorded
	}
	tree.FilesByLineCount = files
	return tree, nil
}

func readTreeAllowance(root, name string) (map[string]int, error) {
	path := filepath.Join(root, ".githooks", name)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("broken guard input %s: %w", path, err)
	}
	out := make(map[string]int)
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.LastIndexAny(line, " \t")
		if idx <= 0 {
			return nil, fmt.Errorf("broken guard input %s: malformed entry %q", path, line)
		}
		key, value := strings.TrimRight(line[:idx], " \t"), strings.TrimSpace(line[idx:])
		if key == "" || value == "" {
			return nil, fmt.Errorf("broken guard input %s: malformed entry %q", path, line)
		}
		for _, c := range value {
			if c < '0' || c > '9' {
				return nil, fmt.Errorf("broken guard input %s: invalid count", path)
			}
		}
		n := 0
		for _, c := range value {
			if n > (int(^uint(0)>>1)-int(c-'0'))/10 {
				return nil, fmt.Errorf("broken guard input %s: invalid count", path)
			}
			n = n*10 + int(c-'0')
		}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("broken guard input %s: duplicate %s", path, key)
		}
		out[key] = n
	}
	return out, nil
}

func lineCount(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := strings.Count(string(b), "\n")
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func isTreeSource(p string) bool {
	return strings.HasSuffix(p, ".go") || strings.HasSuffix(p, ".ts") || strings.HasSuffix(p, ".tsx")
}

func pathIgnored(p string) bool {
	for _, s := range strings.Split(p, "/") {
		if s == "testdata" || s == "node_modules" || s == "dist" {
			return true
		}
	}
	return false
}

func treeTest(p string) bool {
	return strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, ".test.ts") || strings.HasSuffix(p, ".test.tsx") || strings.HasSuffix(p, ".spec.ts") || strings.HasSuffix(p, ".spec.tsx")
}

func generatedFirstTen(b []byte) bool {
	lines := strings.Split(string(b), "\n")
	if len(lines) > 10 {
		lines = lines[:10]
	}
	for _, line := range lines {
		if strings.Contains(line, "Code generated") || strings.Contains(line, "DO NOT EDIT") {
			return true
		}
	}
	return false
}

func treeAllowance(n, limit, record int, listed bool) TreeAllowance {
	a := TreeAllowance{Limit: limit, Current: n, Remaining: max(0, limit-n), State: "within_limit"}
	if listed {
		a.Recorded = &record
	}
	if n > limit {
		if listed && n <= record {
			a.State = "held_debt"
		} else if listed {
			a.State = "growth"
		} else {
			a.State = "unallowlisted_over_limit"
		}
	} else if listed {
		a.State = "cleanup"
	}
	return a
}

func ratchetState(debt, record int, listed bool) string {
	if debt == 0 {
		if listed {
			return "cleanup"
		}
		return "within_limit"
	}
	if !listed {
		return "unallowlisted_over_limit"
	}
	if debt > record {
		return "growth"
	}
	return "held_debt"
}
