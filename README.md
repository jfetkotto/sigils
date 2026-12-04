# sigils

A SystemVerilog language server, built on [`svparse`](https://github.com/jfetkotto/svparse) (lexer/preprocessor/parser) and [`glsp`](https://github.com/tliron/glsp) (LSP transport).

The name is a backronym (**S**till **I**ndexing, **G**ive **I**t **L**onger, **S**orry), or maybe it's that sigils are magical symbols, who knows?

## Install

### Prebuilt binary

Download the archive for your platform from the [latest release](https://github.com/jfetkotto/sigils/releases/latest):

| Platform | Archive |
|----------|---------|
| Linux, x86-64 | `sigils_<version>_linux_amd64.tar.gz` |
| Linux, ARM64 | `sigils_<version>_linux_arm64.tar.gz` |
| macOS, Apple Silicon | `sigils_<version>_darwin_arm64.tar.gz` |

Each archive holds the `sigils` binary (static, no dependencies), `LICENSE` and `README.md`. Unpack it and put `sigils` somewhere on your `PATH`:

```sh
tar xzf sigils_<version>_linux_amd64.tar.gz
install -m 755 sigils ~/.local/bin/
```

To check the download, compare it against `checksums.txt` from the same release: `sha256sum -c --ignore-missing checksums.txt` on Linux, `shasum -a 256 -c --ignore-missing checksums.txt` on macOS.

There is no prebuilt binary for Intel Macs; build from source there. Windows is not supported (see [Limitations](#limitations)): sigils only handles POSIX paths.

### From source

With Go installed:

```sh
go install github.com/jfetkotto/sigils@latest
```

or `@v0.1.0` etc. for a specific release.

### Check it

`sigils` speaks LSP over stdio, so your editor starts it; you don't run it yourself. To see which release you have:

```sh
sigils version
```

## Features

- Go to definition / declaration, including on an `` `include`` path, which jumps to the file the include actually resolved to (through the filelist's `+incdir+` set, not a relative-path guess)
- Hover (types, port/parameter details, doc-adjacent info)
- Completion: symbol names, and named port/parameter-connection completion (`.name(`) at instantiation sites, snippet-aware
- Document symbols (outline)
- Workspace symbol search
- Find references / rename, correctly scoped workspace-wide, including named instantiation-connection sites, resolved from either the port's declaration or any of its connection sites
- Document highlight
- Diagnostics (push model): svparse's own preprocessor/parser errors, republished on open, edit, and file-watcher-triggered reindex (including a cascade to every file that `` `include``s a changed one)
- Workspace/file discovery: finds the root by walking upward for a `.sigils.yaml` marker, then recursively expands its filelists into the full source set (symlink-aware, so a read-only network-cache repo checkout still indexes correctly)

## Configuration

`sigils init [dir]` writes a `.sigils.yaml` for you (in `dir`, default the current directory). Replace the `path/to/filelist.f` placeholder with your top-level filelist (or pass `-filelist path`, repeatable, to name it up front). It will not overwrite an existing file without `-force`, and `-print` shows the file instead of writing it.

A `.sigils.yaml` file at the workspace root marks the root (the same way `.git` does) and names one or more top-level filelists:

```yaml
filelists:
  - path/to/top/filelist.f
```

Each filelist entry may itself point at other filelists (nested, resolved recursively) or at source files directly. If no `.sigils.yaml` is found above the files you open, `sigils` still runs. It just has nothing indexed beyond whatever's currently open in the editor.

## Limitations

`sigils` indexes via svparse, which is **declaration-grade**, not a full elaborator:

- Expression/statement grammar and procedural bodies (`always`, function/task bodies, constraints) are recognized and skipped, not parsed
- No type-checking, width-checking, or elaboration: diagnostics are syntax-level only (malformed directives, unterminated constructs, unresolved `` `include``s), with a minimal-range, push-only (no LSP 3.17 pull) shape
- Unsupported constructs: non-ANSI port declarations, `specparam`, user-defined nettypes, class parameterization (`#(...)` on a class type, `extends`, or instantiation), `` `begin_keywords``/`` `end_keywords``, and a bare (non-typedef'd) enum/struct/union used inline as a variable's type
- A couple of narrow preprocessor edge cases: the escaped-quote-within-stringify macro operator, and an `` `include`` argument built via macro expansion
- POSIX paths only: `file://` URIs with a Windows drive letter aren't converted to native paths, so Windows isn't supported

## Helix example

Helix already ships a built-in `systemverilog`/`verilog` language definition; point it at `sigils` instead of its defaults and set `roots` so Helix's own project detection finds the right root:

```toml
[language-server.sigils]
command = "sigils"

[[language]]
name = "systemverilog"
language-servers = ["sigils"]
roots = [".sigils.yaml"]

[[language]]
name = "verilog"
language-servers = ["sigils"]
roots = [".sigils.yaml"]
```

`roots = [".sigils.yaml"]` matters: without it, Helix's own root detection can lock onto the nearest `.git` (e.g. an IP block's own repo) instead of the outer workspace root. `sigils` re-derives its own root independently either way, but this controls what Helix itself treats as the project root for its own UI purposes.

