package agentsetup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

type MCPSetupState struct {
	AutoUpdate *bool `json:"autoupdate,omitempty"`
}

func mcpSetupStatePath(home string) string {
	return filepath.Join(home, ".blaxel", "mcp", "state.json")
}

func ReadMCPSetupState(home string) (MCPSetupState, error) {
	var state MCPSetupState
	data, err := os.ReadFile(mcpSetupStatePath(home))
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	return state, json.Unmarshal(data, &state)
}

func MCPAutoUpdateOff(home string) bool {
	state, err := ReadMCPSetupState(home)
	return err != nil || state.AutoUpdate != nil && !*state.AutoUpdate
}

func mcpAutoUpdateSavedOff(home string) bool {
	state, err := ReadMCPSetupState(home)
	return err == nil && state.AutoUpdate != nil && !*state.AutoUpdate
}

func SetMCPAutoUpdate(home string, enabled bool) error {
	file := mcpSetupStatePath(home)
	if !enabled {
		data, err := json.MarshalIndent(MCPSetupState{AutoUpdate: &enabled}, "", "  ")
		if err != nil {
			return err
		}
		return writeConfigFile(file, append(data, '\n'))
	}
	if _, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return removeConfigFile(file, []byte("{}\n"))
}

func mcpCreatedPath(home string) string {
	return filepath.Join(home, ".blaxel", "mcp", "created.json")
}

var mcpCreatedMu sync.Mutex

func mcpCreatedFiles(home string) []string {
	var files []string
	data, err := os.ReadFile(mcpCreatedPath(home))
	if err != nil || json.Unmarshal(data, &files) != nil {
		return nil
	}
	return files
}

func mcpConfigCreated(home, file string) bool {
	return slices.Contains(mcpCreatedFiles(home), file)
}

func setMCPConfigCreated(home, file string, created bool) error {
	mcpCreatedMu.Lock()
	defer mcpCreatedMu.Unlock()
	files := mcpCreatedFiles(home)
	if slices.Contains(files, file) == created {
		return nil
	}
	if created {
		files = append(files, file)
	} else {
		files = slices.DeleteFunc(files, func(path string) bool { return path == file })
	}
	list := mcpCreatedPath(home)
	if len(files) == 0 {
		return removeConfigFile(list, []byte("[]\n"))
	}
	data, err := json.MarshalIndent(files, "", "  ")
	if err != nil {
		return err
	}
	return writeConfigFile(list, append(data, '\n'))
}
