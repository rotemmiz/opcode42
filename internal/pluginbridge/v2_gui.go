package pluginbridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
)

// V2GUIBundle is the installed CommonJS bundle and the options for this activation.
type V2GUIBundle struct {
	Code     string          `json:"code"`
	Revision string          `json:"revision"`
	Options  json.RawMessage `json:"options"`
}

// GUIPath reports the resolved bundle of an active plugin.
func (plugin *V2Plugin) GUIPath() string {
	if plugin.guiOnly || plugin.running() {
		return plugin.guiPath
	}
	return ""
}

// ReadGUI reads a resolved bundle and derives its revision from its contents and options.
func (plugin *V2Plugin) ReadGUI() (V2GUIBundle, error) {
	code, err := os.ReadFile(plugin.guiPath)
	if err != nil {
		return V2GUIBundle{}, err
	}
	digest := sha256.New()
	_, _ = digest.Write([]byte(plugin.spec.target + "\x00" + plugin.spec.options + "\x00"))
	_, _ = digest.Write(code)
	return V2GUIBundle{Code: string(code), Revision: hex.EncodeToString(digest.Sum(nil)),
		Options: json.RawMessage(plugin.spec.options)}, nil
}

// GUI reads the registered bundle from the worker's location.
func (host *V2Host) GUI(directory, id string) (V2GUIBundle, bool, error) {
	for _, plugin := range host.Current(directory) {
		if plugin.id == id && plugin.GUIPath() != "" {
			bundle, err := plugin.ReadGUI()
			return bundle, true, err
		}
	}
	return V2GUIBundle{}, false, nil
}
