package sv

import (
	"hash/maphash"

	"github.com/jfetkotto/svparse/v2/preprocessor"
)

// What a file's scan reads, recorded so that ScanIsCurrent can tell whether
// scanning the same text again would give the same result. Rescanning
// unchanged text is not free even when it is quick: it moves the tree
// generation, and the semantic checker then elaborates the whole design again.

// textSeed keys the text hashes. It is chosen at random for each process, so
// text cannot be written to collide with other text.
var textSeed = maphash.MakeSeed()

// textHash identifies a text by its length and 64-bit hash.
type textHash struct {
	n int
	h uint64
}

func hashText(text string) textHash {
	return textHash{len(text), maphash.String(textSeed, text)}
}

// scanInputs is everything a scan of one file read besides the index's
// settings: the file's text, where it started in the macro unit, and each
// include it resolved, in order.
type scanInputs struct {
	text textHash
	// settings is the value of Index.settings the scan read its include
	// resolver, macros and file scope under.
	settings uint64
	// start, header and inUnit are what unitStartLocked gave the scan.
	start          *preprocessor.Macros
	header, inUnit bool
	includes       []includeRead
}

// includeRead is one call the scan made to its include resolver and what it
// returned.
type includeRead struct {
	included, from string
	resolved       string
	err            string
	text           textHash
}

// recordingResolver passes includes through to an IncludeResolver and
// records each one it is asked for.
type recordingResolver struct {
	IncludeResolver
	reads []includeRead
}

func (r *recordingResolver) Resolve(included, from string) (string, string, error) {
	text, resolved, err := r.IncludeResolver.Resolve(included, from)
	read := includeRead{included: included, from: from, resolved: resolved, text: hashText(text)}
	if err != nil {
		read.err = err.Error()
	}
	r.reads = append(r.reads, read)
	return text, resolved, err
}

// ScanIsCurrent reports whether scanning text as uri now would give what the
// index already holds for uri, so a caller may leave it alone. It holds when
// all of these are as they were at uri's last scan:
//
//   - the text itself;
//   - the include resolver, +define+ macros and file scopes (any change to
//     these, or a new compilation unit, counts, see Index.settings);
//   - the macros uri starts from in the compilation unit, compared by
//     identity, as SetFile does to notice a propagation;
//   - every include the scan resolved: replayed in order through a fresh
//     resolver, each must find the same file with the same text, or fail the
//     same way. While they all match the preprocessor makes the same calls,
//     so a header that is opened, edited, saved or replaced is noticed.
//
// It is false for a file whose index entries another file's scan has
// written since (a header that file includes): rescanning puts back what
// uri's own scan gives. It is meant only for opening and closing a file,
// whose text is all that changes there; a rescan prompted by a change to
// something the file reads (a header, a macro) keeps scanning.
//
// A pending rescan (a macro propagation, or an includer's debounced rescan)
// is not affected: it still runs, and brings the file up to date as it would
// have done after a rescan here.
func (ix *Index) ScanIsCurrent(uri, text string) bool {
	ix.mu.RLock()
	last, ok := ix.lastScan[uri]
	settings := ix.settings
	factory := ix.resolverFactory
	scope, scoped := ix.scopes[uri]
	var start *preprocessor.Macros
	var header, inUnit bool
	if !scoped {
		start, header, inUnit = ix.unitStartLocked(uri)
	}
	ix.mu.RUnlock()
	if !ok || last.settings != settings || last.start != start || last.header != header || last.inUnit != inUnit {
		return false
	}
	if last.text != hashText(text) {
		return false
	}
	if len(last.includes) == 0 {
		return true
	}
	if scoped {
		factory = scope.IncludeFactory
	}
	if factory == nil {
		return false
	}
	r := factory()
	for _, read := range last.includes {
		text, resolved, err := r.Resolve(read.included, read.from)
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		if resolved != read.resolved || errText != read.err || hashText(text) != read.text {
			return false
		}
	}
	return true
}
