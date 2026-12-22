package provision

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// ImageHost is the host name that a stand-in for a container image calls.
const ImageHost = "function-images.tenka.internal"

// Tags that tell Tenka what a stand-in runs. Only a principal that may tag the
// function can change them. The function itself cannot.
const (
	ImageTag       = "tenka:image"
	ImageConfigTag = "tenka:image-config"
	maxTagValue    = 256
)

//go:embed function_image.cjs
var functionImage string

// ImageConfig overrides parts of an image. A nil list keeps those of the image.
type ImageConfig struct {
	EntryPoint       []string `json:",omitempty"`
	Command          []string `json:",omitempty"`
	WorkingDirectory string   `json:",omitempty"`
}

// ImageFunction is a function whose code is a container image, at least under
// a condition.
type ImageFunction struct {
	// Certain is false if a condition decides and its result is not known.
	Certain bool
	// URI and Architecture are empty if they depend on the stack.
	URI, Architecture string
	id                string
	properties        map[string]any
	condition         string // "" for a function that is always an image
	otherwise         bool   // the condition selects other code
	uri               any
	config            string
}

// ImageFunctions finds the functions with a container image. It leaves out one
// that the request turns into another kind of function.
func (t *Template) ImageFunctions(selected []string, values Values) ([]ImageFunction, error) {
	var found []ImageFunction
	err := t.each(selected, func(id, kind string, _, properties map[string]any) error {
		if kind != functionType {
			return nil
		}
		f := ImageFunction{id: id, properties: properties, Certain: true}
		code := properties["Code"]
		if branches := conditional(code); branches != nil {
			f.condition, _ = branches[0].(string)
			first, second := fields(branches[1])["ImageUri"], fields(branches[2])["ImageUri"]
			f.otherwise = first == nil
			if code = branches[1]; f.otherwise {
				code = branches[2]
			}
			if first != nil && second != nil {
				return errors.New("put the condition into ImageUri, because both kinds of code are an image")
			}
			holds, known := values.condition(f.condition, 0)
			if known && holds == f.otherwise {
				return nil
			}
			f.Certain = known
		}
		if f.uri = fields(code)["ImageUri"]; f.uri == nil {
			return nil
		}
		f.URI, _ = values.text(f.uri)
		f.Architecture = "x86_64"
		if architectures := f.pick(properties["Architectures"]); architectures != nil {
			f.Architecture = ""
			if list, _ := architectures.([]any); len(list) == 1 {
				f.Architecture, _ = values.text(list[0])
			}
		}
		if tags := properties["Tags"]; tags != nil {
			if _, ok := tags.([]any); !ok {
				return errors.New("the Tags of a function with a container image must be a list")
			}
		}
		var err error
		f.config, err = f.imageConfig(values)
		found = append(found, f)
		return err
	})
	return found, err
}

// conditional returns the arguments of an Fn::If.
func conditional(value any) []any {
	arguments, _ := fields(value)["Fn::If"].([]any)
	if len(arguments) != 3 {
		return nil
	}
	return arguments
}

// split returns what a property is for the image and for the other kind of
// code. A value that does not depend on this condition is the same for both.
func (f ImageFunction) split(value any) (image, other any) {
	image, other = value, value
	if arguments := conditional(value); arguments != nil && arguments[0] == f.condition {
		if image, other = arguments[1], arguments[2]; f.otherwise {
			image, other = other, image
		}
	}
	for _, part := range []*any{&image, &other} {
		if fields(*part)["Ref"] == "AWS::NoValue" {
			*part = nil
		}
	}
	return image, other
}

func (f ImageFunction) pick(value any) any {
	image, _ := f.split(value)
	return image
}

// imageConfig returns the text of ImageConfigTag, or "". The characters of a
// tag do not suffice for a command, so the text is encoded.
func (f ImageFunction) imageConfig(values Values) (string, error) {
	source := f.pick(f.properties["ImageConfig"])
	if source == nil {
		return "", nil
	}
	var config ImageConfig
	list := func(name string) ([]string, error) {
		var texts []string
		value := fields(source)[name]
		items, ok := value.([]any)
		if value != nil && !ok {
			return nil, fmt.Errorf("the ImageConfig needs a list as its %s", name)
		}
		for _, item := range items {
			text, known := values.text(item)
			if !known {
				return nil, fmt.Errorf("the %s in ImageConfig depends on the stack, and the simulator needs it before", name)
			}
			texts = append(texts, text)
		}
		return texts, nil
	}
	var err, commandErr error
	config.EntryPoint, err = list("EntryPoint")
	config.Command, commandErr = list("Command")
	if err = errors.Join(err, commandErr); err != nil {
		return "", err
	}
	if directory := fields(source)["WorkingDirectory"]; directory != nil {
		var known bool
		if config.WorkingDirectory, known = values.text(directory); !known {
			return "", errors.New("the WorkingDirectory in ImageConfig depends on the stack, and the simulator needs it before")
		}
	}
	text, err := json.Marshal(config)
	encoded := base64.StdEncoding.EncodeToString(text)
	if len(encoded) > maxTagValue {
		return "", fmt.Errorf("the ImageConfig has more than %d bytes", maxTagValue*3/4)
	}
	return encoded, err
}

// ParseImageConfig reads the text of ImageConfigTag.
func ParseImageConfig(text string) (config ImageConfig, err error) {
	if text == "" {
		return config, nil
	}
	data, err := base64.StdEncoding.DecodeString(text)
	if err == nil {
		err = json.Unmarshal(data, &config)
	}
	return config, err
}

// StandIn replaces the image by a function that asks Tenka to run it. layer is
// the ARN of EgressLayer. Every other property of the function stays.
func (f ImageFunction) StandIn(layer string) {
	none := map[string]any{"Ref": "AWS::NoValue"}
	set := func(name string, value any) {
		if f.condition == "" {
			if value == nil {
				delete(f.properties, name)
			} else {
				f.properties[name] = value
			}
			return
		}
		_, other := f.split(f.properties[name])
		if value == nil && other == nil {
			delete(f.properties, name)
			return
		}
		if other == nil {
			other = none
		}
		if value == nil {
			value = none
		}
		f.properties[name] = f.under(value, other)
	}
	set("PackageType", nil)
	set("ImageConfig", nil)
	set("Code", map[string]any{"ZipFile": functionImage})
	set("Runtime", "nodejs24.x")
	set("Handler", "index.handler")
	set("Layers", []any{layer})
	tags, _ := f.properties["Tags"].([]any)
	tags = slices.Clone(tags)
	for _, tag := range [][2]any{{ImageTag, f.uri}, {ImageConfigTag, f.config}} {
		if tag[1] == "" {
			continue
		}
		var added any = map[string]any{"Key": tag[0], "Value": tag[1]}
		if f.condition != "" {
			added = f.under(added, none)
		}
		tags = append(tags, added)
	}
	f.properties["Tags"] = tags
}

// under returns value for the image and other for the other kind of code.
func (f ImageFunction) under(value, other any) map[string]any {
	if f.otherwise {
		value, other = other, value
	}
	return map[string]any{"Fn::If": []any{f.condition, value, other}}
}
