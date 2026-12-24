package aws

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/publiclayer"
)

// Support is a private directory for what the simulator prepares next to the
// AWS Emulator, so that whoever starts both does not have to. It holds the
// packages of public Lambda layers and the settings that an AWS account keeps.
// Container images that the simulator builds stay in the container engine.
type Support struct {
	root     *os.Root
	layers   *publiclayer.Store
	settings *settingFiles
	yields   bool // see Accompany
}

// OpenSupport uses the directory of an earlier start or creates it. Only the
// owner may read it, because it holds the values of secret parameters.
func OpenSupport(path string) (support *Support, err error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("--aws-support-dir must be an absolute path")
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return nil, fmt.Errorf("--aws-support-dir: %w", err)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("--aws-support-dir: %w", err)
	}
	support = &Support{root: root}
	defer func() {
		if err != nil {
			support.Close()
		}
	}()
	if info, err := root.Stat("."); err != nil || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("--aws-support-dir must be a directory that only its owner can read")
	}
	layers, err := subdirectory(root, "layers")
	if err != nil {
		return nil, err
	}
	support.layers = publiclayer.Open(layers)
	support.settings, err = openSettingFiles(root)
	return support, err
}

func subdirectory(root *os.Root, name string) (*os.Root, error) {
	if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("--aws-support-dir: %w", err)
	}
	inner, err := root.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("--aws-support-dir: %w", err)
	}
	return inner, nil
}

// Close leaves the content for the next start.
func (s *Support) Close() {
	if s == nil {
		return
	}
	if s.layers != nil {
		s.layers.Close()
	}
	if s.settings != nil {
		_ = s.settings.root.Close()
	}
	_ = s.root.Close()
}

// Accompany prepares for a program that sets up its own account and knows
// nothing of this directory. The account has a Shield Advanced subscription, and
// a parameter of an earlier start does not refuse the same one of this start.
// Call it before UseSupport.
func (s *Support) Accompany() error {
	s.yields = true
	return s.settings.write(setting{Service: "shield", Region: shieldRegion})
}

// UseSupport prepares public layers, and keeps settings from one start to the
// next. Call it before ConfigureProvisioning.
func (r *ServiceRoutes) UseSupport(support *Support) error {
	if r == nil || r.emulator == nil {
		return errors.New("--aws-support-dir requires --aws-emulator-dir")
	}
	r.publicLayers = support.layers
	return r.keepSettings(support)
}
