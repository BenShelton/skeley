package internal

import (
	"bytes"
	"errors"
	"fmt"
	"text/template"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/rs/zerolog"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
	"gopkg.in/yaml.v3"
)

type templateConfig struct {
	PreCmds   []string `yaml:"pre-cmds,omitempty"`
	PostCmds  []string `yaml:"post-cmds,omitempty"`
	NotModule bool     `yaml:"not-module"`
}

type moduleInfo struct {
	Module     string
	BinaryName string
	GoVersion  string
}

type templateVars struct {
	Module     string
	BinaryName string
	GoVersion  string
	Dynamic    map[string]string
}

type SkeleyConfig struct {
	Logger      zerolog.Logger
	InputFS     fs.FS
	OutputPath  string
	DynamicVars map[string]string
}

func NewSkeley(conf SkeleyConfig) *Skeley {
	return &Skeley{
		log:         conf.Logger,
		conf:        conf,
		inputFS:     conf.InputFS,
		outputPath:  conf.OutputPath,
		dynamicVars: conf.DynamicVars,
	}
}

type Skeley struct {
	log         zerolog.Logger
	conf        SkeleyConfig
	inputFS     fs.FS
	outputPath  string
	dynamicVars map[string]string
}

func (s *Skeley) ListTemplates() ([]string, error) {
	entries, err := fs.ReadDir(s.inputFS, ".")
	if err != nil {
		return nil, fmt.Errorf("error listing directory: %w", err)
	}

	templates := []string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		templates = append(templates, e.Name())
	}

	return templates, nil
}

func (s *Skeley) Execute() error {
	s.log.Debug().Msg("attempting to read template config")
	config, err := s.getTemplateConfig()
	if err != nil {
		return err
	}

	vars := templateVars{
		Dynamic: s.dynamicVars,
	}
	if !config.NotModule {
		s.log.Debug().Msg("template is configured as go module, attempting to parse go.mod")
		mod, err := s.parseModule()
		if err != nil {
			return err
		}
		vars.Module = mod.Module
		vars.BinaryName = mod.BinaryName
		vars.GoVersion = mod.GoVersion
	}

	filesFS, err := fs.Sub(s.inputFS, "files")
	if err != nil {
		return fmt.Errorf("error creating subFS: %w", err)
	}

	templateMap, err := s.findAndParseTemplates(filesFS, template.FuncMap{})
	if err != nil {
		return err
	}

	for path, tmpl := range templateMap {
		if err := s.renderFile(tmpl, path, vars); err != nil {
			return err
		}
	}

	return nil
}

func (s *Skeley) getTemplateConfig() (templateConfig, error) {
	content, err := fs.ReadFile(s.inputFS, "config.yaml")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return templateConfig{}, nil
		}
		return templateConfig{}, fmt.Errorf("error reading config: %w", err)
	}

	var conf templateConfig
	if err := yaml.Unmarshal(content, &conf); err != nil {
		s.log.Err(err).Msg("error unmarshalling")
		return templateConfig{}, err
	}

	return conf, nil
}

func (s *Skeley) parseModule() (moduleInfo, error) {
	modBytes, err := os.ReadFile(s.getGoModPath())
	if err != nil {
		s.log.Err(err).Msg("error reading `go.mod`")
		return moduleInfo{}, err
	}

	fl, err := modfile.Parse("go.mod", modBytes, func(path, version string) (string, error) {
		return semver.Canonical(version), nil
	})
	if err != nil {
		s.log.Err(err).Msg("error parsing `go.mod`")
		return moduleInfo{}, err
	}

	return moduleInfo{
		Module:     fl.Module.Mod.Path,
		GoVersion:  fl.Go.Version,
		BinaryName: filepath.Base(fl.Module.Mod.Path),
	}, nil
}

func (s *Skeley) getGoModPath() string {
	return filepath.Join(s.outputPath, "go.mod")
}

func (s *Skeley) findAndParseTemplates(fsys fs.FS, funcMap template.FuncMap) (map[string]*template.Template, error) {
	templates := map[string]*template.Template{}

	err := fs.WalkDir(fsys, ".", func(path string, info fs.DirEntry, e1 error) error {
		if e1 != nil {
			return fmt.Errorf("error from walk function: %w", e1)
		}
		if !info.IsDir() {
			b, e2 := fs.ReadFile(fsys, path)
			if e2 != nil {
				s.log.Err(e2).Str("path", path).Msg("reading template file")
				return e2
			}

			t, e2 := template.New(path).Funcs(funcMap).Parse(string(b))
			if e2 != nil {
				s.log.Err(e2).Str("path", path).Msg("parsing template file")
				return e2
			}

			templates[path] = t
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return templates, nil
}

func (s *Skeley) renderFile(tmpl *template.Template, name string, vars templateVars) error {
	// Our paths could themselves be templates, so render it
	pathTmpl, err := template.New("").Parse(name)
	if err != nil {
		s.log.Err(err).Msg("error creating template from name")
		return err
	}
	nameBuf := &bytes.Buffer{}
	if err := pathTmpl.Execute(nameBuf, vars); err != nil {
		s.log.Err(err).Msg("error executing path template")
		return err
	}

	output := filepath.Join(s.outputPath, nameBuf.String())

	if err := os.MkdirAll(filepath.Dir(output), 0775); err != nil {
		s.log.Err(err).Msg("making containing directory")
		return err
	}

	f, err := os.OpenFile(output, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0664)
	if err != nil {
		s.log.Err(err).Msg("opening target file")
		return err
	}
	defer f.Close()

	if err := tmpl.Execute(f, vars); err != nil {
		s.log.Err(err).Msg("executing template")
		return err
	}

	return nil
}
