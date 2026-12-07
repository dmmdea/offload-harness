package sandbox

// cappedOutputCap is the hard RAM ceiling per stream (stdout/stderr) across
// both Linux and Windows sandboxes, preventing a chatty or malicious child
// from OOMing the parent process while preserving head+tail diagnostics.
const cappedOutputCap = 4 << 20

const cappedTruncMarker = "\n... [sandbox: output truncated] ...\n"

// cappedWriter keeps at most `limit` bytes total: up to half at the head and
// a ring buffer of half at the tail, so a child emitting gigabytes consumes
// O(limit) memory in the parent process.
type cappedWriter struct {
	limit   int
	marker  string
	half    int
	head    []byte
	tail    []byte
	tailPos int
	tailLen int
	capped  bool
}

func newCappedWriter(limit int, marker string) *cappedWriter {
	if limit <= 0 {
		limit = cappedOutputCap
	}
	half := (limit - len(marker)) / 2
	if half < 0 {
		half = 0
	}
	return &cappedWriter{
		limit:  limit,
		marker: marker,
		half:   half,
	}
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	origLen := len(p)
	if origLen == 0 {
		return 0, nil
	}
	if !w.capped {
		if len(w.head)+len(p) <= w.limit {
			w.head = append(w.head, p...)
			return origLen, nil
		}
		// Transition to head+tail ring mode.
		w.capped = true
		combined := make([]byte, len(w.head)+len(p))
		copy(combined, w.head)
		copy(combined[len(w.head):], p)
		w.head = append([]byte(nil), combined[:w.half]...)
		if w.half > 0 {
			w.tail = make([]byte, w.half)
			w.writeTail(combined[w.half:])
		}
		return origLen, nil
	}
	if w.half > 0 {
		w.writeTail(p)
	}
	return origLen, nil
}

func (w *cappedWriter) writeTail(p []byte) {
	if len(p) >= w.half {
		copy(w.tail, p[len(p)-w.half:])
		w.tailPos = 0
		w.tailLen = w.half
		return
	}
	for len(p) > 0 {
		space := w.half - w.tailPos
		n := len(p)
		if n > space {
			n = space
		}
		copy(w.tail[w.tailPos:w.tailPos+n], p[:n])
		w.tailPos = (w.tailPos + n) % w.half
		if w.tailLen+n > w.half {
			w.tailLen = w.half
		} else {
			w.tailLen += n
		}
		p = p[n:]
	}
}

func (w *cappedWriter) String() string {
	if !w.capped {
		return string(w.head)
	}
	out := make([]byte, 0, len(w.head)+len(w.marker)+w.tailLen)
	out = append(out, w.head...)
	out = append(out, w.marker...)
	if w.tailLen == w.half {
		out = append(out, w.tail[w.tailPos:]...)
		out = append(out, w.tail[:w.tailPos]...)
	} else {
		out = append(out, w.tail[:w.tailLen]...)
	}
	return string(out)
}
