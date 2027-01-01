# 0142. Check server settings before startup

- Status: accepted
- Date: 2027-01-01
- Feature: [Server configuration files #1543](https://github.com/KimNorgaard/margit/issues/1543) and [Offline configuration validation #1544](https://github.com/KimNorgaard/margit/issues/1544)
- Supersedes [0014](0014-server-startup.md#configuration) only for the flags-only input rule and list of commands.
  As in [0129](0129-forge-metrics-listener.md), the import restrictions in [0001](0001-project-layout.md#packages) and [0074](0074-web-ui-architecture.md#process-and-credentials) gain one exception for `internal/serverconfig`.

## Context

The [server defaults](../reference/server-defaults.md) depend on which options the operator supplies.
For example, an explicit `-trace-percent=1` needs a collector even though one is the default percentage.
Operators need a way to validate the same settings before mounting them in a deployment.

## Decision

Both `margit-store` and `margit-forge` accept one optional `--config PATH` on `serve`, `config check` and `config show`.
Use Go flag syntax, including the single dash and equals forms.
Read the named local file once at startup.
No automatic search or reload.
For all three commands, including startup, report configuration failures with known setting names and fixed reasons only.
Never echo raw input, unknown names, file contents or nested errors.

### File and precedence

- Version 1 is a UTF-8 JSON object with required `version` equal to integer 1, `server` equal to `margit-store` or `margit-forge` for the chosen command, and a required `settings` object.
  Limit input to 1 MiB.
  Reject comments, trailing data, duplicates, unknown or mis-cased keys, nulls and unsupported versions.
- Each binary owns its schema.
  Use exact `serve` flag names without dashes at the start.
  Exclude `config` and help.
  Use JSON booleans and integers for those flags, strings for durations and other scalar arguments, and arrays of strings for repeatable options.
  Reject wrong types even for overridden settings.
- Apply binary defaults, then file values, then explicit command-line values.
  CLI lists replace file lists as a unit.
  Preserve [current repetition rules](../reference/command-compatibility.md) within the CLI.
  Track presence separately from value, including false, zero, empty strings and explicit defaults.
  Validate combinations on the resolved settings.
- Keep secrets in existing file references and credential providers.
  Keep process-relative paths, AWS SDK discovery, Google Application Default Credentials and dedicated archive credentials.
  Add no environment aliases.
- Share only standard-library decoding, presence and source tracking in `internal/serverconfig`.
  Keep service dependencies and validation in their [respective commands](../concepts/architecture.md#components).
  Add optional keys within version 1 and upgrade binaries before sending them.
  Apply [0003](0003-versioning.md#from-v010) to removals and incompatible changes.

### Offline commands

Run the same parsing and read-only local validation as startup, including required mounted files and key checks.
Report skipped live checks explicitly.
Do not start listeners or workers, clean caches, write files, discover credentials, contact services, probe buckets or run migrations.

- Both offline commands exit 0 on static success, 2 for usage or invalid settings and 1 for local I/O failures.
  Missing required options are invalid settings.
- `config show` requires the same checks and emits JSON with each option's source, default and effective value.
  Only explicitly allowlisted non-sensitive values may appear.
  Redact other defaults and values, including paths, URLs and connection strings.

## Alternatives

- YAML supports comments but adds parser semantics for deployment tools and servers to keep in sync.
  Helm can render JSON from commented YAML values.
- TOML adds another parser and requires a separate rendering path for Helm.
- An environment variable per flag adds another precedence rule and more ways to expose credentials.

## Consequences

- File support is additive.
  [Existing startup checks](0014-server-startup.md#startup), flags-only invocations, listeners, rollout gates and policy defaults stay in force.
  Offline success cannot establish readiness.
- Test both servers against the defaults audit, including explicit defaults, overrides, redaction, invalid combinations and missing files.
  Test every supported key for [observable behavior](../prior-art.md#configuration-that-does-nothing) and verify offline commands make no persistent changes or network calls.
