package functions

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
)

// The bounds of the app settings follow those of the environment of the
// interpreter, which has some variables more.
const (
	maxSettings     = 48
	maxSettingBytes = 6 << 10
)

var settingName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,255}$`)

// keyed are the marks of a connection string that holds a key.
var keyed = regexp.MustCompile(`(?i)\b(?:AccountKey|SharedAccessKey|SharedAccessSignature|InstrumentationKey)\s*=`)

// only are settings of the platform with the one value that is true here.
var only = map[string]string{"FUNCTIONS_WORKER_RUNTIME": "python", "FUNCTIONS_EXTENSION_VERSION": "~4", "WEBSITE_RUN_FROM_PACKAGE": "1", "WEBSITE_TIME_ZONE": "UTC", "TZ": "UTC"}

func refuse(format string, args ...any) error {
	return arm.Refuse(400, "InvalidRequestContent", format, args...)
}

// checkSettings refuses app settings that hold a key, that the simulator
// cannot follow or that do not fit.
func checkSettings(settings map[string]string) error {
	if len(settings) > maxSettings {
		return refuse("An app has at most %d app settings in the simulator.", maxSettings)
	}
	seen, size := map[string]bool{}, 0
	for _, name := range slices.Sorted(maps.Keys(settings)) {
		value, upper := settings[name], strings.ToUpper(name)
		size += len(name) + len(value)
		switch {
		case size > maxSettingBytes:
			return refuse("The app settings of an app have at most %d bytes in the simulator.", maxSettingBytes)
		case !settingName.MatchString(name):
			return refuse("The name of an app setting has letters, digits, underscores, periods and hyphens: %.100q.", name)
		case seen[upper]:
			return refuse("The app setting %s is given twice, in another letter case.", name)
		case !utf8.ValidString(value) || strings.ContainsRune(value, 0):
			return refuse("The value of the app setting %s is not a text.", name)
		case keyed.MatchString(value):
			return refuse("The app setting %s has a connection string with a key. The simulator takes no keys. For the storage account of the simulator, leave the setting out or set %s__accountName.", name, name)
		case strings.HasPrefix(value, "@Microsoft."):
			return refuse("The app setting %s refers to Key Vault or App Configuration. The simulator does not resolve that.", name)
		case only[upper] != "" && !strings.EqualFold(value, only[upper]):
			return refuse("The app setting %s can only be %q in the simulator.", name, only[upper])
		case upper == "PYTHON_SCRIPT_FILE_NAME" || strings.HasPrefix(upper, "PYTHON_ENABLE_") || strings.HasPrefix(upper, "AZUREFUNCTIONSJOBHOST__"):
			return refuse("The simulator does not follow the app setting %s. Change host.json or the code instead.", name)
		}
		seen[upper] = true
	}
	return nil
}

// setting finds an app setting. Its name has no letter case in Azure.
func (a *app) setting(name string) (string, bool) {
	if value, there := a.settings[name]; there {
		return value, true
	}
	for other, value := range a.settings {
		if strings.EqualFold(other, name) {
			return value, true
		}
	}
	return "", false
}

var reference = regexp.MustCompile(`%[^%]*%`)

// resolve puts app settings into a member of a binding, such as %QUEUE%.
func (a *app) resolve(f *function, text string) (string, error) {
	if len(text) > maxRoute {
		return "", wrong("The function %s has a binding with a text longer than %d bytes.", f.Name, maxRoute)
	}
	missing := ""
	out := reference.ReplaceAllStringFunc(text, func(name string) string {
		value, there := a.setting(strings.Trim(name, "%"))
		if !there {
			missing = name
		}
		return value
	})
	if missing != "" {
		return "", wrong("The function %s names the app setting %.100s, which does not exist.", f.Name, missing)
	}
	return out, nil
}

// disabled reports whether a function is switched off.
func (a *app) disabled(f *function) bool {
	value, _ := a.setting("AzureWebJobs." + f.Name + ".Disabled")
	return f.Off || strings.EqualFold(value, "true") || value == "1"
}

// environment is what the code finds in its environment variables.
func (a *app) environment() map[string]string {
	all := map[string]string{"AZURE_FUNCTIONS_ENVIRONMENT": "Production", "FUNCTIONS_WORKER_RUNTIME": "python", "FUNCTIONS_WORKER_RUNTIME_VERSION": "3.12",
		"FUNCTIONS_EXTENSION_VERSION": "~4", "WEBSITE_SITE_NAME": a.name, "WEBSITE_HOSTNAME": a.host() + siteDomain}
	maps.Copy(all, a.settings)
	return all
}
