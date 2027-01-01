# Command compatibility before v0.1.0

Use the `version` subcommand in scripts for all three binaries.
Both servers print `serve --help` to **stderr and exit 2**, even on an explicit request for help.
Use a separate step to capture help in scripts that stop on error.
Exit 2 alone cannot distinguish help from bad arguments.

## Observed behavior

[Audit #1541](https://github.com/KimNorgaard/margit/issues/1541) used local Go 1.27.5 builds of [b39c89dd](https://github.com/KimNorgaard/margit/tree/b39c89dd2e82c3fccd4c79a050e0ab1e503f64ea/cmd) with an empty home and no inherited credentials.
The table covers user-facing commands, excluding internal Git and rendering helpers.
Numbers are process exit codes.
To reproduce the help results, build with `go build -o ./bin/ ./cmd/margit ./cmd/margit-store ./cmd/margit-forge` and run each binary directly.

```sh
./bin/margit-store serve --help || echo "store exit $?"
./bin/margit-forge serve --help || echo "forge exit $?"
```

| Input | `margit` | `margit-store` | `margit-forge` |
|---|---|---|---|
| No arguments, `help`, `-h` or `--help` at root | Help on stdout, 0 | Usage on stderr, 2 | Usage on stderr, 2 |
| Explicit command help | `help repo view` or `repo view --help` on stdout, 0 | `serve --help`, `token issue --help` on stderr, 2 | `serve --help`, `database check --help`, `project --help` on stderr, 2 |
| `version` alone | `margit <version>` on stdout, 0 | `margit-store <version>` on stdout, 0 | `margit-forge <version>` on stdout, 0 |
| Root `--version` or `-v` | `margit version <version>` on stdout, 0 | Usage on stderr, 2 | Usage on stderr, 2 |
| Unknown command or flag | Diagnostic on stderr, 2 except for help and completion cases below | Usage on stderr, 2 | Usage on stderr, 2 |
| Conflicting options, exit 2 | `admin token revoke` with both `--id` and `--subject` | `serve -store=gcs -bucket=x -s3-path-style=false` rejects even explicit false | `serve` with a valid storage URL and `-api-merges -recover-merges=false` |
| Flag spelling | `--host HOST` or `--host=HOST`, `-json` fails | `-listen ADDR` or `--listen=ADDR`, `-l` fails | Same as storage |
| Argument order | `--json` before the command or either side of the repository | Subcommand first, no positional arguments to `serve` | Subcommand first, flags before the repository in `project`, no positional arguments to `serve` |

- A bare boolean means true.
  Use `--json=false`, `-s3-path-style=false` (S3 only) or `-api-merges=false`.
  A separate `false` becomes a positional argument in all three binaries.
- `--` ends option parsing.
  Use it before a leading dash in a reviewer handle.
  Both servers also stop parsing at the first positional argument, so `serve -- --help` and `serve extra --help` report unexpected arguments.
  [Forge projection](../how-to/deploy-forge.md#replay-repository-activity) accepts `-- org/repo` after the flags.
  With missing local files this reached file loading (1), while putting the repository before the flags failed usage checks (2).
- Repeating `-store=s3 -store=gcs` selects GCS.
  Preserve repeatable lists such as `-scope` and `-projected-repository` when generating arguments.
- Both servers accept `serve -h` and `serve -help` with the same result as `serve --help`.
  The client accepts `help badcmd` with an unknown-topic message and exit 0.
  A successful help lookup therefore cannot establish that a command exists.
  `margit completion zhs` also exits 0 and prints help to stdout.
  Check the shell name before redirecting the output to a completion file.

## Deployment and script checks

Compared flag names with built-in help and inspected argument order without running the deployments.

- [Storage deployment](../how-to/deploy-storage.md) and the [development wrapper](https://github.com/KimNorgaard/margit/blob/b39c89dd2e82c3fccd4c79a050e0ab1e503f64ea/dev/margit-dev.sh#L60-L66) use single-dash names, attached values and bare booleans.
  The wrapper passes `-scope` twice on token issue.
- [Forge deployment](../how-to/deploy-forge.md) uses both attached and separate values and puts the project repository last.
  [Compose](https://github.com/KimNorgaard/margit/blob/b39c89dd2e82c3fccd4c79a050e0ab1e503f64ea/compose.yaml#L211-L233) supplies `serve` in the entrypoint and single-dash options in the command.
- The [full stack bootstrap](https://github.com/KimNorgaard/margit/blob/b39c89dd2e82c3fccd4c79a050e0ab1e503f64ea/dev/full/margit-dev-full.sh#L192) extracts the ID from `margit --json repo create demo/hello` on stdout.
  Preserve the global flag position and keep diagnostics on stderr.

## Recommendation

No command compatibility blocker was found in the examples checked for v0.1.0.
Keep current inputs and exit codes for this release.
Track help and parser changes in [#1549](https://github.com/KimNorgaard/margit/issues/1549) alongside the [rollout inventory](https://github.com/KimNorgaard/margit/issues/1540).

- Show the command first, then flags, then operands, for example `margit repo view --json acme/widgets` and `margit-forge serve -storage-url=https://git.example.com`.
  Group server help by required settings, listeners, identity, persistence, optional features and diagnostics.
- Aim for explicit help and version on stdout (0), runtime failures on stderr (1), and a short usage error with a help hint on stderr (2).
  Review the server help stream and status change separately and preserve [credential-safe diagnostics for `project`](https://github.com/KimNorgaard/margit/blob/b39c89dd2e82c3fccd4c79a050e0ab1e503f64ea/cmd/margit-forge/project.go#L24-L37).
- Keep Go `flag` for servers and Cobra for the client under [ADR 0014](../adr/0014-server-startup.md) and [ADR 0040](../adr/0040-cli-commands-and-client.md).
  Changing the root help or version exit status of `margit-store` needs an ADR superseding the usage rule in ADR 0014 even if the parser stays.
  Custom usage text and handling `flag.ErrHelp` can align help without replacing either parser.
  Cobra offers a help tree and completion, but `go version -m` showed only the client links Cobra and pflag.
  Adoption adds both to server upgrades, plus mousetrap on Windows, and requires revisiting the [forge import rules](https://github.com/KimNorgaard/margit/blob/b39c89dd2e82c3fccd4c79a050e0ab1e503f64ea/.golangci.yaml#L94-L115).
  Default shorthand and interspersed parsing could reject `-listen` or accept misplaced flags.
  Require an ADR before replacing the parser, replay previous deployment arguments and test streams and statuses against this table.
  [ADR 0003](../adr/0003-versioning.md#from-v010) treats removal of a configuration key as breaking from v0.1.0.
