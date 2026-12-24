# goide

GoLand code intelligence for the command line, made for coding agents such as Copilot CLI. No IDE has to run.

It follows two JetBrains articles: [how Netflix put a CLI and a warm process around the IntelliJ engine](https://blog.jetbrains.com/ai/2026/10/how-netflix-made-ai-coding-agents-more-efficient/), and [the plan for an IDE CLI](https://blog.jetbrains.com/blog/2026/12/15/redefining-the-ide-intelligence-delivered-everywhere/). The main idea from both: an agent asks about symbols and their relations, not about cursor positions.

```console
$ goide usages Memory.Get
store.Memory.Get  store/store.go:25  0 direct usages, 1 through interfaces

via interface example.com/probe/store.Store.Get  1 usage; a call there can run this method
api/api.go
  15  [Server.Handle]  u, err := s.Store.Get(r.URL.Query().Get("id"))
```

## Install

You need Go, and macOS or Linux on x64 or arm64.

```sh
go install github.com/dave92082/goide@latest
goide setup   # downloads the latest server, about 300 MB
# Read the agreement that it names, then:
goide setup --accept-eula
```

`go install` puts `goide` in `$(go env GOPATH)/bin`, or in `GOBIN` if you set it. That directory must be in your `PATH`. Run the same command again to upgrade goide itself.

`goide setup` looks up the latest [Go by GoLand](https://open-vsx.org/extension/JetBrains/goland-server) extension on Open VSX, downloads the server that it names from JetBrains, and verifies the SHA-256 checksum. Run it again to upgrade; it downloads nothing when you have the latest build. It shows a progress bar in a terminal and plain lines elsewhere, both on stderr. An upgrade stops the running servers and deletes older downloads. When the agreement changed, you have to accept it again.

Downloads go to `~/Library/Application Support/goide/servers` on macOS and `~/.local/share/goide/servers` on Linux. To use your own copy instead, run `goide setup --server <directory>` with an unpacked extension or server. Before the first setup, goide uses the newest server that it finds in the extensions of VS Code or Cursor.

## Use it with Copilot CLI

The skill in `.github/skills/goide` tells Copilot when to call `goide`. It is active in this directory. To use it in a Go repository, add it there:

```sh
cd <your repository>
copilot skill add --project <path to your goide clone>/.github/skills/goide/SKILL.md
```

If Copilot still starts with grep, add this line to `.github/copilot-instructions.md` there: "For any question about or change to Go code, load the goide skill first."

To run it without a permission prompt for each call: `copilot --allow-tool 'shell(goide:*)'`. The rule does not match `rtk goide`, so the skill tells Copilot to call `goide` directly. This rule also covers `rename --apply` and `fix --apply`, which write files.

## Commands

Run `goide help` for the list and `goide <command> -h` for the flags. Every command accepts `--json` and `--root`. Exit codes: 0 for an answer, 1 for a failure, 2 for a wrong command line. `check` returns 0 also when it finds problems.

## How it works

```
goide (short-lived) -> lsp-router -> intellij-server (one per project, warm) -> index
```

- **Names** are resolved with the Go parser over the files on disk, plus `go list` for dependencies. The symbol search of the server returns 200 results at most and misses some qualified names, so it is only a fallback.
- **Relations, inspections and refactorings** come from GoLand.
- **The warm process** is the server itself. `lsp-router`, which JetBrains ships with it, connects each call and starts the server when needed. goide adds a lock, because calls that race on a cold start would otherwise start several servers.
- **Compiler check:** when GoLand reports an error, `check` compiles the package with `go vet`, and leaves the error out if the compiler accepts the code. The preview build reports false errors for some generic code.

The project root is the `go.work` directory, else the git root, else the module directory.

## Operation

| | |
| --- | --- |
| `goide status` | the server, the projects, their memory |
| `goide warmup` | index a project before an agent needs it |
| `goide stop [--all] [--purge]` | stop servers, and with `--purge` delete their indexes |
| `GOIDE_IDLE_TIMEOUT` | how long an unused server keeps running, `30m` by default |
| `GOIDE_CACHE` | where the indexes live, the user cache directory by default |
| `GOIDE_SERVER` | another server for one call |
| `IJ_JAVA_OPTIONS` | JVM options, for example `-Xmx4g` for a very large project |

A server for a repository with 3,000 Go files used 1.4 to 3 GB of memory and about 2 GB of disk.

## Limits

- Preview builds of the server expire 30 days after their release. Then run `goide setup` to upgrade. JetBrains plans to require a license from version 1.0.
- The JetBrains agreement allows wrappers for internal use. It does not allow redistributing the server, so `.gitignore` excludes it.
- goide starts the server with data sharing set to `none`.
- `rename` does not move files, and calls made by reflection or from code outside the project are not visible. There is no debugger or profiler support.

## Development

```sh
git clone https://github.com/dave92082/goide && cd goide
go install .
go test ./...
GOIDE_INTEGRATION=1 go test ./internal/cli   # against the configured server
```

## License

goide is licensed under the [Apache License 2.0](LICENSE).

The license covers goide only. The GoLand server that `goide setup` downloads is proprietary JetBrains software under its own agreement, and is not part of this repository. goide is not affiliated with or endorsed by JetBrains. GoLand and JetBrains are trademarks of JetBrains s.r.o.
