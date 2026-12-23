package provision

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ImageHost is the host name that a stand-in for a container image calls.
const ImageHost = "function-images.tenka.internal"

// imageMark starts the code of a stand-in. Its line tells Tenka what to run, so
// that only a principal who may change the code can change the image.
const imageMark = "// tenka-image "

//go:embed function_image.cjs
var functionImage string

// ImageConfig overrides parts of an image. A nil list keeps those of the image,
// and an empty one removes them.
type ImageConfig struct {
	EntryPoint       []string `json:",omitzero"`
	Command          []string `json:",omitzero"`
	WorkingDirectory string   `json:",omitempty"`
}

// ImageFunction is a function whose code is a container image, at least under
// a condition.
type ImageFunction struct {
	// Certain is false if a condition of the function or of its code decides and
	// the result is not known.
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
// that the request does not create or turns into another kind of function.
func (t *Template) ImageFunctions(selected []string, values Values) ([]ImageFunction, error) {
	var found []ImageFunction
	err := t.each(selected, func(id, kind string, resource, properties map[string]any) error {
		if kind != functionType {
			return nil
		}
		f := ImageFunction{id: id, properties: properties, Certain: true}
		if name, ok := resource["Condition"].(string); ok {
			created, known := values.condition(name, 0)
			if known && !created {
				return nil
			}
			f.Certain = known
		}
		code := properties["Code"]
		if branches := conditional(fields(code)); branches != nil {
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
			f.Certain = f.Certain && known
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
		var err error
		f.config, err = f.imageConfig(values)
		found = append(found, f)
		return err
	})
	return found, err
}

// split returns what a property is for the image and for the other kind of
// code. A value that does not depend on this condition is the same for both.
func (f ImageFunction) split(value any) (image, other any) {
	image, other = value, value
	if arguments := conditional(fields(value)); arguments != nil && arguments[0] == f.condition {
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

// imageConfig returns the configuration as one word.
func (f ImageFunction) imageConfig(values Values) (string, error) {
	source := f.pick(f.properties["ImageConfig"])
	var config ImageConfig
	list := func(name string) ([]string, error) {
		value := fields(source)[name]
		if value == nil {
			return nil, nil
		}
		items, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("the ImageConfig needs a list as its %s", name)
		}
		texts := []string{}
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
	return base64.StdEncoding.EncodeToString(text), err
}

// ParseStandIn reads the image and its configuration from the code of a
// stand-in. ok is false for the code of another function.
func ParseStandIn(code string) (uri string, config ImageConfig, ok bool) {
	line, _, _ := strings.Cut(code, "\n")
	words := strings.Split(strings.TrimPrefix(line, imageMark), " ")
	if !strings.HasPrefix(line, imageMark) || len(words) != 2 || words[1] == "" {
		return "", config, false
	}
	data, err := base64.StdEncoding.DecodeString(words[0])
	if err != nil || json.Unmarshal(data, &config) != nil {
		return "", ImageConfig{}, false
	}
	return words[1], config, true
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
	set("Code", map[string]any{"ZipFile": map[string]any{"Fn::Join": []any{"", []any{imageMark + f.config + " ", f.uri, "\n" + functionImage}}}})
	set("Runtime", "nodejs24.x")
	set("Handler", "index.handler")
	set("Layers", []any{layer})
}

// under returns value for the image and other for the other kind of code.
func (f ImageFunction) under(value, other any) map[string]any {
	if f.otherwise {
		value, other = other, value
	}
	return map[string]any{"Fn::If": []any{f.condition, value, other}}
}
