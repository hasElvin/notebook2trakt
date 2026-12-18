package app

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// PageFile is a photo whose file name is its page number (e.g. "7.jpg").
type PageFile struct {
	PageNo int
	Path   string
}

var photoExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true}

// ScanFolder finds page photos named <number>.jpg/.jpeg/.png (any case) and
// returns them in page order. Warnings describe ignored files, duplicate
// numbers and gaps in the numbering.
func ScanFolder(dir string) ([]PageFile, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	var files []PageFile
	var warnings []string
	byNo := map[int]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		base := strings.TrimSuffix(name, filepath.Ext(name))
		n, err := strconv.Atoi(strings.TrimSpace(base))
		switch {
		case !photoExts[ext] && (ext == ".heic" || ext == ".heif"):
			warnings = append(warnings, fmt.Sprintf("%s: HEIC is not supported, export it as JPEG", name))
			continue
		case !photoExts[ext] || err != nil || n <= 0:
			warnings = append(warnings, fmt.Sprintf("%s: ignored (expected names like 1.jpg, 2.jpg, …)", name))
			continue
		}
		if prev, dup := byNo[n]; dup {
			warnings = append(warnings, fmt.Sprintf("%s: page %d already taken by %s, ignored", name, n, prev))
			continue
		}
		byNo[n] = name
		files = append(files, PageFile{PageNo: n, Path: filepath.Join(dir, name)})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].PageNo < files[j].PageNo })
	for i := 1; i < len(files); i++ {
		for missing := files[i-1].PageNo + 1; missing < files[i].PageNo; missing++ {
			warnings = append(warnings, fmt.Sprintf("page %d is missing (no %d.jpg)", missing, missing))
		}
	}
	return files, warnings, nil
}
