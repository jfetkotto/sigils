<p align="center">
  <img src="img/sigils-social-13-Zenbones-Light-Water.svg" alt="sigils logo" width="640">
</p>

# sigils

A SystemVerilog language server, built on [`svparse`](https://github.com/jfetkotto/svparse) (lexer, preprocessor, parser, semantic model, elaborator and linter) and [`glsp`](https://github.com/tliron/glsp) (LSP transport).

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

Flags, for your editor's server command: `-log-file <path>` (log there instead of stderr) and `-verbosity <n>` (-4 none to 2 debug). `sigils init` writes a config file (see [Configuration](#configuration)).

## Features

- Go to definition / declaration, including on an `` `include`` path, which jumps to the file the include actually resolved to (through the filelist's `+incdir+` set, not a relative-path guess)
- Semantic tokens: every name the semantic model resolves is coloured by what it is (package, type, parameter, port, signal, function, enum member, ...); `semanticTokens: false` in `.sigils.yaml` turns it off
- Outline: modules, ports and declarations, plus `always`/`initial`/`final` processes (with their sensitivity) and generate constructs, with the declarations inside nested under them
- Hover (the declaration, plus what the name or expression means: resolved type, width, and constant value, including the width an assignment evaluates it at)
- Completion: symbol names, and named port/parameter-connection completion (`.name(`) at instantiation sites, snippet-aware
- Signature help: the signature of the function or task being called, with the argument being typed highlighted
- Folding ranges
- Workspace symbol search
- Find references / rename, correctly scoped workspace-wide, including named instantiation-connection sites, resolved from either the port's declaration or any of its connection sites
- Document highlight
- Diagnostics (push model): svparse's preprocessor/parser errors plus semantic and lint findings (see Configuration), republished on open, edit, and file-watcher-triggered reindex (including a cascade to every file that `` `include``s a changed one). Each message ends with the IEEE 1800-2023 clause that states the rule, as `(LRM 6.22.3)`, so that it can be looked up
- Workspace/file discovery: finds the root by walking upward for a `.sigils.yaml` marker, then recursively expands its filelists into the full source set (symlink-aware, so a read-only network-cache repo checkout still indexes correctly)

## Configuration

`sigils init [dir]` writes a `.sigils.yaml` for you (in `dir`, default the current directory). It spells out every option, with each lint rule at the level it runs at by default, so there is something complete to edit; replace the `path/to/filelist.f` placeholder with your top-level filelist (or pass `-filelist path`, repeatable, to name it up front). It will not overwrite an existing file without `-force`, and `-print` shows the file instead of writing it.

A `.sigils.yaml` file at the workspace root marks the root (the same way `.git` does) and names one or more top-level filelists:

```yaml
filelists:
  - path/to/top/filelist.f
```

The source files of `filelists` are read as a compiler given the whole list would read them: a `` `define `` in one file holds in the files after it, until an `` `undef ``. When an edit changes a definition, the later files that use it are reread about half a second after you stop typing. A header guarded against repeated inclusion therefore expands once per list, not once per file. Library (`-v`) files are read on their own, with only the `+define+` macros. This adds an ordered pass before indexing; `carryMacros: false` turns it off and reads every file on its own.

A workspace that builds the same sources two ways (an ASIC netlist and an FPGA prototype, say) can name the second build's filelists too, so the names only it declares still resolve:

```yaml
filelists:
  - asic/top.f
referenceFilelists:
  - fpga/design.f
```

Files reached only through `referenceFilelists` are read so goto-definition, hover and completion find what they declare. Each is scanned under the `+define+` and `+incdir+` of its own filelist, so its conditional code follows its own build (an interface declared under `` `ifdef PROTOTYPE `` is there), and none of its defines reach the files of `filelists`. They are not part of the design the semantic model and diagnostics check: no diagnostics or lint for them (syntax errors show only while the file is open), and a file `filelists` also reaches stays in that view. Where both define a name, the design's declaration wins. The `` `ifdef `` code of the other build is not active in your view.

Semantic diagnostics (unresolved modules, illegal assignments and drivers, duplicate definitions, and the other checks svparse's semantic model makes) are published a moment after the last edit, in addition to the immediate syntax errors. A file that does not parse shows only its syntax errors. To keep syntax errors only, set `semanticDiagnostics: false`.

A pass that is still running after 10 seconds says so in the client's log (`window/logMessage`). One that runs longer than `semanticTimeLimit` (a duration such as `30s` or `2m`; default `30s`, many times the few seconds a full pass takes on the largest designs measured; `0` for no limit) is given up: nothing from it is published, the diagnostics already shown stay, the client is told which limit applied (a warning the first time in a session, then only in its log), and the checks run again only once the index or the settings change: an edit, a change on disk to a file that is not open, a reading of the workspace again (after a filelist changes), or a restart with other settings. Saving an open file without changing it does not retry the pass. Like every setting in `.sigils.yaml`, `semanticTimeLimit` is read when the language server starts: restart the language server after changing it. Nothing is ever published from part of a pass, so the limit decides only whether a design that slow is checked, never what a file shows.

`checkAssignments: true` also type-checks continuous and procedural assignments (an `enum` assigned an integer, unpacked arrays of different sizes, a class handle assigned a number), using the parameter values of each instance. It is off by default because on a large design it can add half again to the time elaboration takes and about a third to the memory used. On a design that is already slow to elaborate, diagnostics arrive later with it on, but none are lost (unless the pass runs past `semanticTimeLimit`, above). It has no effect with `semanticDiagnostics: false`.

On a large workspace (where the whole pass takes more than about 0.3 s) a change is analysed for the changed file only, so its errors and lint findings appear in about a second on a million-line design; the whole workspace is re-checked about two seconds after you stop typing, which refreshes other files the change affected. When a big workspace is first opened, the open files are answered before the rest.

svparse's lint rules (unused and undriven signals, latch inference, blocking assignments in sequential blocks, width truncation, overlapping drivers, and so on) are published with them, as warnings or hints. Tune them in the same file, using the rule names from `svparse lint --list-rules`:

```yaml
lint:
  rules:
    unused-signal: "off"
    implicit-net: error
  ignore:
    - third_party/**
```

`lint: {enabled: false}` turns them off. A single finding can be silenced in the source with `// svparse: disable=<rule>` (this line), `disable-next-line=<rule>` or `disable-file=<rule>`. Lint stops with the semantic diagnostics when `semanticDiagnostics: false`.

Go-to-definition and find-references can be answered from svparse's semantic model, which resolves names through scopes, imports, packages, instance ports and parameters and class members instead of by spelling, and tells apart same-named symbols (a local shadowing a port, one signal name in two modules). It is off by default; turn it on with `semanticNavigation: true`. Where the model has no answer for a request (an `import` line, a name it cannot resolve) the lexical lookup answers it. The first request after an edit rebuilds the index of the whole workspace (about 11 ms on the benchmark workspace). Rename follows the model too when it resolves the name: it renames the references the model resolved, the member selects of that name it could not resolve and, for a function or task argument, the sites that name it in a call. It stays lexical, with the same filtering as find-references, when any indexed file in the workspace does not parse, when the name is written in a `with` clause (LRM 18.7), when a place it would change is not exactly the name, or when the model has no answer. With or without the model, a rename that starts on a macro argument is refused if the macro pastes the argument into a longer name (LRM 22.5.1), as ``` `define REG(n) logic n``_q; ``` does; an argument the macro only passes through is renamed as any other name. This is not noticed everywhere: a call in an inactive `` `ifdef `` branch, a call in a header whose macro is no longer defined at the end of the file that includes it (or any macro from the including file, with `carryMacros: false`), and a paste that forms only a number or part of a string are renamed as any other name. A rename that starts outside the call is not refused, so check its edits where a macro pastes the name.

Each filelist entry may itself point at other filelists (nested, resolved recursively) or at source files directly. If no `.sigils.yaml` is found above the files you open, `sigils` still runs. It just has nothing indexed beyond whatever's currently open in the editor.

## Limitations

- svparse's [known differences](https://github.com/jfetkotto/svparse#known-differences) apply: a few illegal constructs are not reported (an output port driving an enum variable, for one), `defparam` paths with indices are not followed, and the undeclared-name check does not look into primitives (UDPs) or checkers
- Diagnostics are push-only (no LSP 3.17 pull)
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

