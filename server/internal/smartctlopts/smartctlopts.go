// Package smartctlopts holds the whitelists for values that end up
// interpolated into a smartctl command line run as root on the host —
// shared between the server (validates on settings save) and
// cmd/collector (re-validates independently before ever building a
// command, since it's the one that actually executes smartctl).
//
// This is its own small package, not part of internal/store, so that
// cmd/collector (a host CLI binary that never touches SQLite) doesn't pull
// in modernc.org/sqlite and everything else store imports just for two
// string slices and a map.
package smartctlopts

// ValidDevices and ValidNocheck are smartctl's -d/-n values.
var (
	ValidDevices = []string{"auto", "ata", "scsi", "sat", "sat,12", "sat,16", "usbcypress", "usbjmicron", "usbsunplus", "usbinitio", "usbprolific", "marvell"}
	ValidNocheck = []string{"never", "sleep", "standby", "idle"}
)

// ValidActions whitelists the UI-triggerable smartctl actions (self-test
// trigger/abort, SMART on/off, autosave, offline-auto).
var ValidActions = map[string]bool{
	"test_short": true, "test_long": true, "test_conveyance": true, "test_abort": true,
	"smart_on": true, "smart_off": true,
	"saveauto_on": true, "saveauto_off": true,
	"offlineauto_on": true, "offlineauto_off": true,
}

// ActionFlags maps a UI action name to its smartctl argument list.
var ActionFlags = map[string][]string{
	"test_short":      {"-t", "short"},
	"test_long":       {"-t", "long"},
	"test_conveyance": {"-t", "conveyance"},
	"test_abort":      {"-X"},
	"smart_on":        {"-s", "on"},
	"smart_off":       {"-s", "off"},
	"saveauto_on":     {"-S", "on"},
	"saveauto_off":    {"-S", "off"},
	"offlineauto_on":  {"-o", "on"},
	"offlineauto_off": {"-o", "off"},
}

// Contains reports whether v is present in list.
func Contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
