package aws

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
)

// Limits of the parts of an image that are read into memory.
const (
	imageManifestLimit = 4 << 20
	imageConfigLimit   = 8 << 20
)

var (
	imageURI = regexp.MustCompile(`^([0-9]{12})\.dkr\.ecr\.([a-z0-9-]{1,32})\.(?:amazonaws\.com|localhost(?::[0-9]{1,5})?)/(` + repositoryName + `)(?::([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})|@(sha256:[0-9a-f]{64}))?$`)
	imageSum = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// The media types of single images and of lists of images.
	imageTypes = strings.Join([]string{"application/vnd.docker.distribution.manifest.v2+json", "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.oci.image.index.v1+json"}, ", ")
	// Lambda and container registries name architectures in different ways.
	imageArchitectures = map[string]string{"x86_64": "amd64", "arm64": "arm64"}
)

// errNoImage is the answer for a repository, a tag or a digest that the
// registry does not have.
var errNoImage = errors.New("the registry does not have it")

type imagePart struct {
	Digest string
	Size   int64
}

// functionImage is one image for one architecture in the registry of the AWS
// Emulator.
type functionImage struct {
	emulator             *localEmulator
	repository           string
	token                string
	pinned               string // the name with the digest, which can be the one of a list
	digest, architecture string
	config               imagePart
	layers               []imagePart
	settings             []byte // the content of config
	entrypoint, command  []string
}

// findImage reads what an image consists of. The operator reads it, as the
// Lambda service does with its own permission for the repository.
func (e *localEmulator) findImage(ctx context.Context, uri, account, architecture string) (*functionImage, error) {
	parts := imageURI.FindStringSubmatch(uri)
	if parts == nil || parts[1] != account {
		return nil, errors.New("it is not in an Amazon ECR repository of this account")
	}
	reference := parts[4] + parts[5]
	if reference == "" {
		reference = "latest"
	}
	var answer struct {
		AuthorizationData []struct{ AuthorizationToken string }
	}
	if err := e.jsonCall(ctx, parts[2], "ecr", cognitoMedia, "GetAuthorizationToken", map[string]any{}, &answer); err != nil {
		return nil, err
	}
	if len(answer.AuthorizationData) != 1 {
		return nil, errors.New("the AWS Emulator gives no access to its container registry")
	}
	image := &functionImage{emulator: e, repository: parts[3], token: answer.AuthorizationData[0].AuthorizationToken, architecture: imageArchitectures[architecture]}
	var manifest struct {
		Config    imagePart
		Layers    []imagePart
		Manifests []struct {
			imagePart
			Platform struct{ Architecture, OS string }
		}
	}
	read := func(reference string) error {
		data, err := image.read(ctx, "manifests/"+reference, imageManifestLimit)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		image.digest = "sha256:" + hex.EncodeToString(sum[:])
		if strings.HasPrefix(reference, "sha256:") && !e.layers.means(reference, data) || json.Unmarshal(data, &manifest) != nil {
			return errors.New("its manifest is damaged")
		}
		return nil
	}
	if err := read(reference); err != nil {
		return nil, err
	}
	image.pinned = strings.TrimSuffix(strings.TrimSuffix(uri, "@"+parts[5]), ":"+parts[4]) + "@" + image.digest
	if list := manifest.Manifests; len(list) != 0 {
		manifest.Manifests = nil
		found := false
		for _, one := range list {
			if one.Platform.OS == "linux" && one.Platform.Architecture == image.architecture && imageSum.MatchString(one.Digest) {
				found = true
				if err := read(one.Digest); err != nil {
					return nil, err
				}
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("it has no variant for the architecture %s of the function", architecture)
		}
	}
	image.config, image.layers = manifest.Config, manifest.Layers
	for _, part := range append([]imagePart{image.config}, image.layers...) {
		if !imageSum.MatchString(part.Digest) || part.Size < 0 {
			return nil, errors.New("its manifest is damaged")
		}
	}
	settings, err := image.read(ctx, "blobs/"+image.config.Digest, imageConfigLimit)
	if err != nil {
		return nil, err
	}
	var config struct {
		Architecture string
		Config       struct{ Entrypoint, Cmd []string }
	}
	if sum := sha256.Sum256(settings); "sha256:"+hex.EncodeToString(sum[:]) != image.config.Digest || json.Unmarshal(settings, &config) != nil {
		return nil, errors.New("its configuration is damaged")
	}
	if config.Architecture != image.architecture {
		return nil, fmt.Errorf("it is for the architecture %s, and the function is for %s", config.Architecture, architecture)
	}
	image.settings, image.entrypoint, image.command = settings, config.Config.Entrypoint, config.Config.Cmd
	return image, nil
}

func (i *functionImage) get(ctx context.Context, path string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+i.emulator.host+"/v2/"+i.repository+"/"+path, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Basic "+i.token)
	request.Header.Set("Accept", imageTypes)
	response, err := i.emulator.layers.translate(i.emulator.transport).RoundTrip(request)
	if err != nil {
		return nil, errors.New("the AWS Emulator does not answer")
	}
	switch response.StatusCode {
	case http.StatusOK:
		return response, nil
	case http.StatusNotFound:
		err = errNoImage
	default:
		err = fmt.Errorf("the registry of the AWS Emulator refuses it (HTTP %d)", response.StatusCode)
	}
	_ = response.Body.Close()
	return nil, err
}

func (i *functionImage) read(ctx context.Context, path string, limit int64) ([]byte, error) {
	response, err := i.get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("a part of it cannot be read")
	}
	return data, nil
}

// name is the name of the image in the container engine.
func (i *functionImage) name() string {
	return "tenkacloud-function:" + strings.TrimPrefix(i.digest, "sha256:")
}

// load copies the image into the container engine. The engine needs no access
// to the registry.
func (i *functionImage) load(ctx context.Context, engine string) error {
	process := exec.CommandContext(ctx, engine, "load", "--quiet")
	var reason tailWriter
	process.Stderr = &reason
	input, err := process.StdinPipe()
	if err != nil {
		return err
	}
	if err := process.Start(); err != nil {
		return errors.New("the container engine does not start")
	}
	err = i.archive(ctx, input)
	if err != nil && !errors.Is(err, syscall.EPIPE) {
		// A half image must not look like a whole one, so the engine ends before
		// its input does. An engine that closed its input sees no end, and may
		// not have said why yet.
		_ = process.Process.Kill()
	}
	_ = input.Close()
	if failed := process.Wait(); failed != nil && (err == nil || reason.String() != "") {
		err = errors.New("the container engine cannot load it: " + reason.String())
	}
	return err
}

// archive writes the image in the format of docker save.
func (i *functionImage) archive(ctx context.Context, out io.Writer) error {
	archive := tar.NewWriter(out)
	write := func(name string, size int64, content io.Reader) error {
		if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: size, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := io.Copy(archive, content)
		return err
	}
	hexadecimal := func(part imagePart) string { return strings.TrimPrefix(part.Digest, "sha256:") }
	layers := make([]string, len(i.layers))
	for n, layer := range i.layers {
		layers[n] = hexadecimal(layer) + ".tar"
	}
	index, err := json.Marshal([]map[string]any{{"Config": hexadecimal(i.config) + ".json", "RepoTags": []string{i.name()}, "Layers": layers}})
	if err != nil {
		return err
	}
	if err := errors.Join(write("manifest.json", int64(len(index)), strings.NewReader(string(index))),
		write(hexadecimal(i.config)+".json", int64(len(i.settings)), strings.NewReader(string(i.settings)))); err != nil {
		return err
	}
	written := map[string]bool{}
	for n, layer := range i.layers {
		if written[layer.Digest] {
			continue
		}
		written[layer.Digest] = true
		response, err := i.get(ctx, "blobs/"+layer.Digest)
		if err != nil {
			return err
		}
		sum := sha256.New()
		err = write(layers[n], layer.Size, io.TeeReader(response.Body, sum))
		_ = response.Body.Close()
		if err != nil {
			return fmt.Errorf("a layer of it cannot be copied: %w", err)
		}
		if "sha256:"+hex.EncodeToString(sum.Sum(nil)) != layer.Digest {
			return errors.New("a layer of it is damaged")
		}
	}
	return archive.Close()
}
