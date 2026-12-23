# Agent instructions

These rules apply to every coding agent and contributor working in this
repository.

## Branches

Never commit directly to `main` or `devel`. Every change goes
**branch -> devel -> main**:

1. Cut a branch from `devel`, named for the kind of change:
   `feature/<slug>`, `bugfix/<slug>`, `perf/<slug>`, `ci/<slug>`,
   `chore/<slug>`. One change per branch.
2. When it is ready (see "Before merging"), merge it into `devel` with a
   merge commit: `git merge --no-ff <branch>`.
3. `main` holds released code only. At a release, `devel` is merged into
   `main` and the merge is tagged `vX.Y.Z`; the tag triggers the release
   workflow (goreleaser).

## Git commits

Never add a `Co-Authored-By: Claude ...` trailer (or any other
AI-attribution line, such as "Generated with ...") to commit messages or
pull request descriptions. End the commit message after its last content
line.

## Commit messages

Keep commit messages short: a concise, accurate subject line plus at most
1-3 sentences in the body stating what changed. Do not include root-cause
narratives, symptom walkthroughs, or alternatives-considered discussion.

## Writing style

Never use the em-dash character in any output: prose, docs, commit messages,
code comments, all of it. Use a comma, colon, parentheses, or split into two
sentences instead.

Use UK English spelling everywhere: docs, comments, commit messages and
user-facing text (colour, organisation, licence, centre, behaviour, -ise).
Identifiers from other packages and the LSP protocol (`Initialize`,
`semanticTokens`) and the `LICENSE` file keep their own spelling.

Doc comments explain why, not just what.

## How requests and diagnostics run at once

```
client --> dispatcher --+--> hover, definition, ... (together)  --> view --+
 (lspserver/serve.go)   |                                                  +--> one sema.Model
                        +--> edits and everything else (alone)             |    per index generation
timer --------------------> diagnostics pass (one at a time) --> checker --+
```

- **Dispatcher.** The methods in `concurrent` run on their own goroutines.
  Every other message is handled alone, in order, after the requests sent
  before it have ended. So a request is never answered from a later edit than
  it was asked about, and several of its reads of the documents and index
  agree with each other.
- **View** (`Service.view`). One compilation and model for each state of the
  index, built by whoever needs it first and never changed afterwards.
  Requests use it with no lock held.
- **Checker** (`Service.checker`). Runs diagnostics over the same view, and
  owns the elaborated design and cached results. `Service.Edited` cancels a
  pass whose view is out of date.
- **svparse** makes this safe: its `sema.Model` may be read concurrently. Its
  rules are in svparse's `AGENTS.md`, under "Concurrent Model".

## What every change must keep

Adding or changing a request:

- Put a method in `concurrent` only if it just reads what client messages
  change, and never uses `glsp.Context.Call`: the reply cannot be read while
  an edit is waiting for that request, which deadlocks. Left out, it is safe.
- Anything it fills lazily on the server or service needs its own lock (as
  `tokMu` and the include cache have).
- Edits wait for running requests, so a slow one delays typing. Anything that
  can take a large part of a second needs a different design (a snapshot of
  what it reads), not just a place in `concurrent`.
- Add it to `TestRequestsAtOnceWithEdits`, or the race detector never sees it.

Using the model:

- A query starts with `s = s.view()` and holds no lock after that. Do not
  take the checker's lock, or wait for a pass, from a request.
- Never change a view's fields, the parse trees it holds, or anything svparse
  returned from it. State built later for a view needs its own lock (`navMu`).
- Ask with `Query` and `QueryAssign`, never `Bind` or `BindAssign`: those
  record upward references and so change what diagnostics report.
- Never share a `sema.Instance` or `sema.Env`, or add files to a compilation
  that a view already holds.

Diagnostics:

- Only the checker runs them, so there is one pass at a time.
- A cancelled or partial result (design, diagnostics) is never cached or
  published. Check for cancellation after each long step.
- Whatever changes the index must reach `scheduleSemantic`, which calls
  `Edited`.
- Settings have their own lock (`cfgMu`) so changing them never waits.
- No pass runs while the workspace is being read (`beginIndexing` to
  `endIndexing`): over a partly read index it reports modules and names as
  missing that are only not read yet. What changed meanwhile is kept, and
  `endIndexing` schedules the pass. A later reading begins once its
  filelists have been read, before it changes the index: until then the
  index still holds the whole workspace.
- During the first reading, no diagnostics are shown for a file published
  before the workspace's include directories and macros were set up, nor for
  a document opened by then (`holdSyntax` to `releaseSyntax`): a file parsed
  without them reports errors it does not have. When that reading has scanned
  everything it found, a document opened meanwhile that it did not scan is
  scanned again (from its buffer, or if closed from disk, or from its last
  text when not on disk), and every held file the client is shown is
  published. `sv.Index.SetFile` does not write a scan whose settings changed
  while it ran; it scans again.
- No limit decides what is published: a pass either finishes and publishes
  everything, or keeps and publishes nothing, so what a file shows never
  depends on how fast the pass ran. An edit ends a pass early, and so does the
  workspace's `semanticTimeLimit` (`semantic.PassLimits`); a pass given up at
  the limit says so once and is not run again until the index or the settings
  change (`Service.Abandoned`), so nothing may schedule or arm a pass for it.
  svparse's own limits (instances, depth, generate iterations) bound a runaway
  design.

Reading and watching the workspace:

Once the watch has caught up, the index should match what a fresh server would
build from the same files, whatever was deleted, rewritten or moved during the
reading. The `TestRandomChanges` tests compare the two; the known exceptions are
listed there and at `watchFiles`. It rests on these rules:

- Files are read before they are watched, so one changed in between gives no
  event. A reading stamps each file before first reading it and notes each read
  that fails (`readStamps`), and `watchFiles` compares the files with that once
  the watch is in place. Anything new that is read and watched needs both.
- A filelist, or a source file one names, that is not there is recorded and
  watched like the rest, and the workspace is read again when it appears, also
  as the target of a dangling symlink that a filelist names. While a filelist is
  missing its last text stands in for it, so its files stay; they go when no
  filelist names it any more. One that is there but cannot be read is tried again
  until it can be, at growing intervals.
- An `include` that does not resolve is remembered (`sv.Index.Misses`), and
  its file is scanned again when a file it may mean appears (`headerWatch`).
- Every scan goes through `sv.Index.SetFile`, which reports a file whose includes
  changed (`OnIncludes`), so a header is watched whichever scan reached it: the
  watcher's, an edit's or the macro timer's.
- Whatever starts being watched later is watched first and read after.
- `Server.syncMu` keeps the readings, the watcher's batches and the macro timer's
  refresh apart, or one could write what it read before another did. No message
  handler may take it.
- Something that stays missing is looked for once, and must never look changed.
  Compare a file by looking up the same name in the same way as when it was
  read (`lookUp`), never by a path worked out from it: cleaning a path with
  `..` can lead to another file.

Not covered by the dispatcher: the file watcher, the macro timer and
workspace indexing change the index in the background, so a request can see
such a change part way through. Index methods each lock for themselves.

`serve.go` stands in for glsp's server loop. When upgrading glsp, compare it
with glsp's `server/handle.go`. Upgrading svparse, read its release for new
state in the model, and run the tests with `-race`.

## Before merging

Run what CI runs:

```sh
go build ./... && go vet ./... && go mod tidy -diff && go test ./... -race
go test ./... -run '^$' -bench . -benchtime=1x
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.8.0 ./...
test -z "$(gofmt -l .)"
```

After touching anything above, also repeat the concurrency tests:

```sh
go test -race ./internal/semantic ./internal/lspserver -run 'AtOnce|Wait|Cancels|Serve' -count=20
```
