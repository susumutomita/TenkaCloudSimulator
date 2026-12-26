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

// ImagePin is the image that a name meant when the function got it. As in
// Lambda, the function keeps that image when a tag moves.
type ImagePin struct {
	Name  string `json:",omitempty"` // from the template
	Image string `json:",omitempty"` // the name with a digest
}

// imageNote is what the first line of a stand-in says in one word. The name of
// the image follows, because the template can compute it.
type imageNote struct {
	ImageConfig
	ImagePin
}

// ImageFunction is a function whose code is a container image, at least under
// a condition.
type ImageFunction struct {
	// Certain is false if a condition of the function or of its code decides and
	// the result is not known.
	Certain bool
	// URI and Architecture are empty if they depend on the stack.
	URI, Architecture string
	Pin               ImagePin // empty until somebody knows the digest
	id                string
	properties        map[string]any
	condition         string // "" for a function that is always an image
	otherwise         bool   // the condition selects other code
	uri               any
	config            ImageConfig
}

// HasImages reports a function that is a container image, at least under a
// condition.
func (t *Template) HasImages(selected []string) bool {
	found := false
	_ = t.each(selected, func(_, kind string, _, properties map[string]any) error {
		found = found || kind == functionType && choosesImage(properties["Code"])
		return nil
	})
	return found
}

func choosesImage(code any) (found bool) {
	eachBranch(code, func(code any) { found = found || fields(code)["ImageUri"] != nil })
	return found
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
			created, known := values.condition(name)
			if known && !created {
				return nil
			}
			f.Certain = known
		}
		code := properties["Code"]
		if branches := conditional(fields(code)); branches != nil {
			for _, branch := range branches[1:] {
				if conditional(fields(branch)) != nil && choosesImage(branch) {
					return errors.New("the Code has an image under a condition within another condition. Combine both into one condition")
				}
			}
			f.condition, _ = branches[0].(string)
			first, second := fields(branches[1])["ImageUri"], fields(branches[2])["ImageUri"]
			f.otherwise = first == nil
			if code = branches[1]; f.otherwise {
				code = branches[2]
			}
			if first != nil && second != nil {
				return errors.New("put the condition into ImageUri, because both kinds of code are an image")
			}
			holds, known := values.condition(f.condition)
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

func (f ImageFunction) imageConfig(values Values) (config ImageConfig, err error) {
	// A part can depend on other conditions than the code. nil is no value.
	choose := func(name string, value any) (any, error) {
		for conditional(fields(value)) != nil {
			var known bool
			if value, known = values.branch(fields(value)); !known {
				return nil, fmt.Errorf("the %s depends on a condition that the simulator does not know before the stack", name)
			}
		}
		if fields(value)["Ref"] == noValue {
			value = nil
		}
		return value, nil
	}
	source, err := choose("ImageConfig", f.pick(f.properties["ImageConfig"]))
	if err != nil {
		return config, err
	}
	list := func(name string) ([]string, error) {
		value, err := choose(name+" in ImageConfig", fields(source)[name])
		if value == nil {
			return nil, err
		}
		items, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("the ImageConfig needs a list as its %s", name)
		}
		texts := []string{}
		for _, item := range items {
			if item, err = choose(name+" in ImageConfig", item); err != nil {
				return nil, err
			}
			if item == nil {
				continue
			}
			text, known := values.text(item)
			if !known {
				return nil, fmt.Errorf("the %s in ImageConfig depends on the stack, and the simulator needs it before", name)
			}
			texts = append(texts, text)
		}
		return texts, nil
	}
	var commandErr error
	config.EntryPoint, err = list("EntryPoint")
	config.Command, commandErr = list("Command")
	if err = errors.Join(err, commandErr); err != nil {
		return config, err
	}
	directory, err := choose("WorkingDirectory in ImageConfig", fields(source)["WorkingDirectory"])
	if directory != nil {
		var known bool
		if config.WorkingDirectory, known = values.text(directory); !known {
			return config, errors.New("the WorkingDirectory in ImageConfig depends on the stack, and the simulator needs it before")
		}
	}
	return config, err
}

// readNote reads the first line of a stand-in.
func readNote(code string) (note imageNote, name string, ok bool) {
	line, _, _ := strings.Cut(code, "\n")
	word, name, _ := strings.Cut(strings.TrimPrefix(line, imageMark), " ")
	data, err := base64.StdEncoding.DecodeString(word)
	if !strings.HasPrefix(line, imageMark) || err != nil || json.Unmarshal(data, &note) != nil {
		return imageNote{}, "", false
	}
	return note, name, true
}

// ParseStandIn reads the image and its configuration from the code of a
// stand-in. ok is false for the code of another function. A stand-in names its
// image by a digest, unless Tenka could not know the name before the stack did.
func ParseStandIn(code string) (uri string, config ImageConfig, ok bool) {
	note, uri, ok := readNote(code)
	if !ok || uri == "" || strings.Contains(uri, " ") {
		return "", ImageConfig{}, false
	}
	if note.Name == uri { // Another parameter can have changed the name since then.
		uri = note.Image
	}
	return uri, note.ImageConfig, true
}

// standInNote reads the note in the code of a function in a prepared template.
func standInNote(code any) (note imageNote, ok bool) {
	join, _ := fields(fields(code)["ZipFile"])["Fn::Join"].([]any)
	if len(join) != 2 {
		return note, false
	}
	parts, _ := join[1].([]any)
	if len(parts) == 0 {
		return note, false
	}
	text, _ := parts[0].(string)
	note, _, ok = readNote(text)
	return note, ok
}

// HasStandIns reports a prepared template with a stand-in, at least under a
// condition.
func (t *Template) HasStandIns() bool {
	found := false
	_ = t.each([]string{functionType}, func(_, _ string, _, properties map[string]any) error {
		eachBranch(properties["Code"], func(code any) {
			_, ok := standInNote(code)
			found = found || ok
		})
		return nil
	})
	return found
}

// Keep takes the pin of the stand-in that the stack has. CloudFormation does not
// notice that a tag moved, so an update without a new name changes no image.
func (f *ImageFunction) Keep(present *Template) {
	eachBranch(fields(fields(present.resources[f.id])["Properties"])["Code"], func(code any) {
		if note, ok := standInNote(code); ok {
			f.Pin = note.ImagePin
		}
	})
}

// StandInCode is the code of a stand-in for an image that somebody has found.
func StandInCode(config ImageConfig, pin ImagePin) string {
	return pin.mark(config) + pin.Name + "\n" + functionImage
}

// mark is the first line of a stand-in up to the name of its image.
func (p ImagePin) mark(config ImageConfig) string {
	if p.Name == p.Image {
		p = ImagePin{} // The name has a digest itself.
	}
	note, _ := json.Marshal(imageNote{config, p}) // never fails
	return imageMark + base64.StdEncoding.EncodeToString(note) + " "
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
	set("Code", map[string]any{"ZipFile": map[string]any{"Fn::Join": []any{"", []any{f.Pin.mark(f.config), f.uri, "\n" + functionImage}}}})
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
