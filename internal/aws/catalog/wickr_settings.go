package catalog

import (
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
)

// wickrNeeds lists the settings of a security group that the API reference
// allows only beside another setting.
var wickrNeeds = []struct{ setting, needs string }{
	{"enableRestrictedGlobalFederation", "globalFederation"},
	{"calling.canVideoCall", "calling.canStart11Call"},
	{"forceOpenAccess", "enableOpenAccessOption"},
	{"locationAllowMaps", "locationEnabled"},
	{"maxAutoDownloadSize", "enableFileDownload"},
}

var wickrValues = []struct {
	setting string
	values  []int64
}{{"maxAutoDownloadSize", []int64{512000, 7340032}}, {"shredder.intensity", []int64{0, 20, 60, 100}}, {"federationMode", []int64{0, 1, 2}}}

// wickrGroupRules checks the settings of a security group as they will be
// stored. A setting that is absent is off.
func wickrGroupRules(settings map[string]any) error {
	number := func(path string) (int64, bool) {
		n, set := Number(lookupPath(settings, path))
		return int64(n), set
	}
	refuse := func(setting, format string, args ...any) error {
		return wickrInvalid("securityGroupSettings."+setting, format, args...)
	}
	for _, rule := range wickrNeeds {
		if value := lookupPath(settings, rule.setting); value != nil && value != false && lookupPath(settings, rule.needs) != true {
			return refuse(rule.setting, "The setting needs %s.", rule.needs)
		}
	}
	for _, rule := range wickrValues {
		if n, set := number(rule.setting); set && !slices.Contains(rule.values, n) {
			return refuse(rule.setting, "The value is one of %v.", rule.values)
		}
	}
	if n, set := number("maxNonSsoSessionMinutes"); set && n != 0 && (n < 60 || n > 525600) {
		return refuse("maxNonSsoSessionMinutes", "The value is 0 or 60 to 525600.")
	}
	if n, set := number("passwordRequirements.minLength"); set && (n < 8 || n > 256) {
		return refuse("passwordRequirements.minLength", "The value is 8 to 256.")
	}
	if mode, _ := number("federationMode"); settings["enableGuestFederation"] == true && mode == 0 && settings["globalFederation"] != true {
		return refuse("enableGuestFederation", "The setting needs federation with other networks.")
	}
	return nil
}

// wickrNeverSet are the network settings that need a part of AWS Wickr which
// does not exist here.
var wickrNeverSet = map[string]string{
	"dataRetention":           "The simulator has no data retention bot.",
	"enableTrustedDataFormat": "The simulator has no key access server for OpenTDF.",
}

func wickrCheckSettings(input map[string]any) error {
	settings, _ := input["settings"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(wickrNeverSet)) {
		if settings[name] == true {
			return wickrInvalid("settings."+name, "%s", wickrNeverSet[name])
		}
	}
	return nil
}

func wickrGetSettings(_ *request, _ *sql.Tx, network row) (map[string]any, error) {
	all := map[string]any{}
	for name := range wickrNeverSet {
		all[name] = false
	}
	chosen, _ := network.Document["settings"].(map[string]any)
	maps.Copy(all, chosen)
	return wickrSettings(all)
}

func wickrUpdateSettings(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	changes, _ := q.input["settings"].(map[string]any)
	if popup, sent := changes["consentPopup"].(map[string]any); sent && popup["closeButtonLabel"] == nil {
		popup["closeButtonLabel"] = "Acknowledge"
	}
	settings, _ := network.Document["settings"].(map[string]any)
	if settings == nil {
		settings = map[string]any{}
	}
	maps.Copy(settings, changes)
	network.Document["settings"] = settings
	if err := updateUnchecked(tx, network); err != nil {
		return nil, err
	}
	return wickrSettings(changes)
}

// wickrSettings lists network settings in the order of their names.
func wickrSettings(settings map[string]any) (map[string]any, error) {
	items := []any{}
	for _, name := range slices.Sorted(maps.Keys(settings)) {
		text, err := json.Marshal(settings[name])
		if err != nil {
			return nil, err
		}
		kind := "object"
		if _, ok := settings[name].(bool); ok {
			kind = "boolean"
		}
		items = append(items, map[string]any{"optionName": name, "value": string(text), "type": kind})
	}
	return map[string]any{"settings": items}, nil
}
