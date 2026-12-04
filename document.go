package goapitomcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

// An overlay must resolve new references with the same loader and access
// policy used for the source document.
type openAPIDocument struct {
	spec           *openapi3.T
	loader         *openapi3.Loader
	location       *url.URL
	skipValidation bool
}

func loadOpenAPIDocument(ctx context.Context, cfg Config) (*openAPIDocument, error) {
	if cfg.Spec == nil {
		return nil, errors.New("Spec is required")
	}
	data, err := io.ReadAll(cfg.Spec)
	if err != nil {
		return nil, fmt.Errorf("read OpenAPI spec: %w", err)
	}

	loader := openapi3.NewLoader()
	loader.Context = ctx
	loader.IncludeOrigin = true // Overlays can target explicitly written false, zero or empty fields.

	reader, err := referenceReader(cfg)
	if err != nil {
		return nil, err
	}
	loader.ReadFromURIFunc = reader
	loader.IsExternalRefsAllowed = reader != nil

	location := cfg.SpecBaseURI
	if location == nil {
		location = &url.URL{Path: "openapi.yaml"}
	}
	doc, err := loader.LoadFromDataWithPath(data, location)
	if err != nil {
		return nil, fmt.Errorf("load OpenAPI spec: %w", err)
	}
	if !doc.IsOpenAPI30() && !doc.IsOpenAPI31OrLater() {
		return nil, fmt.Errorf("unsupported OpenAPI version %q: expected OpenAPI 3.0, 3.1 or 3.2", doc.OpenAPI)
	}
	if !cfg.SkipValidation {
		if err := doc.Validate(loader.Context); err != nil {
			return nil, fmt.Errorf("validate OpenAPI spec: %w", err)
		}
	}

	return &openAPIDocument{spec: doc, loader: loader, location: location, skipValidation: cfg.SkipValidation}, nil
}

func referenceReader(cfg Config) (openapi3.ReadFromURIFunc, error) {
	var local openapi3.ReadFromURIFunc
	switch {
	case cfg.RefFS != nil:
		local = fsRefReader(cfg.RefFS, fsRefRoot(cfg.SpecBaseURI))
	case cfg.SpecBaseURI != nil && !(cfg.ReadRemoteRef != nil && isRemoteRef(cfg.SpecBaseURI)):
		root, err := resolveRefRoot(cfg)
		if err != nil {
			return nil, err
		}
		local = guardedRefReader(root)
	}
	readRemote := cfg.ReadRemoteRef
	if readRemote == nil {
		return local, nil
	}
	return func(loader *openapi3.Loader, uri *url.URL) ([]byte, error) {
		if isRemoteRef(uri) {
			return readRemote(loader.Context, uri)
		}
		if local == nil {
			return nil, fmt.Errorf("no local reference root configured for %q", uri)
		}
		return local(loader, uri)
	}, nil
}

func (source *openAPIDocument) operationLocation(operation *openapi3.Operation) *url.URL {
	// Relative references introduced by an overlay belong to the operation's source file.
	if origin := operation.Origin; origin != nil && origin.Key != nil && origin.Key.File != "" {
		if uri, err := url.Parse(origin.Key.File); err == nil {
			return uri
		}
	}
	return source.location
}

func (source *openAPIDocument) validateOverlayPaths(paths *openapi3.Paths) error {
	if source.skipValidation {
		return nil
	}
	var options []openapi3.ValidationOption
	if source.spec.IsOpenAPI32OrLater() {
		options = append(options, openapi3.IsOpenAPI32OrLater())
	} else if source.spec.IsOpenAPI31OrLater() {
		options = append(options, openapi3.IsOpenAPI31OrLater())
	}
	return paths.Validate(source.loader.Context, options...)
}

func isRemoteRef(uri *url.URL) bool {
	return uri.Scheme == "https" || uri.Scheme == "http"
}

func validateLocalRefURI(uri *url.URL) error {
	if uri.Scheme != "" && uri.Scheme != "file" {
		return fmt.Errorf("remote OpenAPI refs are not supported: %s", uri.String())
	}
	if uri.Host != "" {
		return fmt.Errorf("OpenAPI refs with hosts are not supported: %s", uri.String())
	}
	return nil
}

func resolveRefRoot(cfg Config) (string, error) {
	if cfg.RefRoot != "" {
		return cleanAbs(cfg.RefRoot)
	}
	if cfg.SpecBaseURI == nil {
		return "", errors.New("SpecBaseURI is required when RefRoot is not set")
	}
	if cfg.SpecBaseURI.Scheme != "" && cfg.SpecBaseURI.Scheme != "file" {
		return "", fmt.Errorf("SpecBaseURI scheme %q cannot be used for local refs", cfg.SpecBaseURI.Scheme)
	}
	if cfg.SpecBaseURI.Host != "" {
		return "", fmt.Errorf("SpecBaseURI host %q is not supported for local refs", cfg.SpecBaseURI.Host)
	}
	basePath := filepath.FromSlash(cfg.SpecBaseURI.Path)
	if basePath == "" {
		return "", errors.New("SpecBaseURI must include a local file path")
	}
	return cleanAbs(filepath.Dir(basePath))
}

func guardedRefReader(refRoot string) openapi3.ReadFromURIFunc {
	return func(_ *openapi3.Loader, uri *url.URL) ([]byte, error) {
		if err := validateLocalRefURI(uri); err != nil {
			return nil, err
		}
		candidate, err := cleanAbs(filepath.FromSlash(uri.Path))
		if err != nil {
			return nil, err
		}
		if !isWithinRoot(refRoot, candidate) {
			return nil, fmt.Errorf("OpenAPI ref %q escapes RefRoot %q", candidate, refRoot)
		}
		root, err := os.OpenRoot(refRoot)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		name, err := filepath.Rel(refRoot, candidate)
		if err != nil {
			return nil, err
		}
		return root.ReadFile(name)
	}
}

func fsRefRoot(specBaseURI *url.URL) string {
	if specBaseURI == nil || specBaseURI.Path == "" {
		return "."
	}
	root := path.Dir(path.Clean(specBaseURI.Path))
	return strings.TrimPrefix(root, "/")
}

func fsRefReader(files fs.FS, refRoot string) openapi3.ReadFromURIFunc {
	return func(_ *openapi3.Loader, uri *url.URL) ([]byte, error) {
		if err := validateLocalRefURI(uri); err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(path.Clean(uri.Path), "/")
		if name == "." || name == "" {
			return nil, errors.New("empty OpenAPI ref path")
		}
		if refRoot != "." && !isWithinRoot(refRoot, name) {
			return nil, fmt.Errorf("OpenAPI ref %q escapes RefFS root %q", name, refRoot)
		}
		return fs.ReadFile(files, name)
	}
}

func cleanAbs(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty path")
	}
	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		path = abs
	}
	return filepath.Clean(path), nil
}

func isWithinRoot(root string, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}
