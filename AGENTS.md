# Plugin discovery and module activation

Before reporting a plugin as missing an import or requiring a manual import,
check the plugin discovery and application build paths.

- `cmd/plugin-discovery/main.go` recursively scans the configured plugin
  directories. It skips `_test.go` files and imports each package containing
  the literal `func init()` signature in a Go source file. Discovery currently
  uses a text scan, not Go AST analysis.
- `make update-plugins` runs discovery for `APP_PLUGIN_FOLDER` and writes
  anonymous imports to each folder's `generated_plugins.go`. Do not edit these
  generated files by hand.
- The shared Makefile's `build` target depends on `config`, which runs plugin
  discovery for the application and also runs `make update-plugins` in the
  framework directory. Check application overrides before assuming this build
  path applies. Plain `go build` does not run the Makefile's discovery step.
- A discovered package's `init()` runs when the application imports its
  generated plugin package. Modules can register themselves there; the module
  lifecycle then calls `Setup()` and `Start()`. Runtime activation depends on
  the module's configuration checks, not merely on the generated import.
- For example, when `enterprise/clashx` is present, its `init()` registers the
  module and its `Setup()` / `Start()` check `clashx.enabled`. After discovery
  and a successful build, `clashx.enabled: true` enables it when a valid proxy
  source is configured. It does not require a manual `Start()` call or an
  additional import in `enterprise/init.go`.

A checked-in generated import list may be stale. Verify discovery output and
that the application imports the generated package before concluding that a
plugin cannot activate. Source files and dependencies must be available when
building; configuration alone cannot add a plugin to an existing binary.
