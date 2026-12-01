package fleetnode

// The media-job door (ADR 0077): POST /fleet/media-job takes ONE image, video, animation, audio or
// ComfyUI-graph job from a holder of the fleet token TOGETHER WITH the input files that job reads, so a
// machine with no render lane of its own can have a still animated, a character retargeted onto a
// driver video or a voice cloned from a sample, with the files a node cannot otherwise get.
//
// The media tasks sent over /fleet/dispatch read NODE-LOCAL paths only; they stay exactly as they
// were (and need the bearer like every lane). This door is the one that writes caller-supplied bytes to the node's disk, so it is closed unless
// the node opted in (fleet_media_inputs), holds a fleet token and has a media task bound
// (config.MediaInputsAdmissible), and the bearer is checked before a byte of the body is read. The bundle
// is a gzip-tar the node checks against its declared sha256, extracts (regular files only, confined
// names, byte caps: internal/composebundle) into a fresh directory under <media_dir>/fleet-inputs, and
// then sniffs by magic bytes per field kind: a file that is not the kind of media its field names is
// refused. The directory lives exactly as long as the job and a startup sweep retries a crash's leftovers.
// The inner task is then built by the SAME builder /fleet/dispatch uses, with each input field rewritten
// to the extracted absolute path, so a media job renders byte-for-byte like the local call it replaces.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/composebundle"
	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
)

// MediaJobTask is the fleet task type the media-job door admits.
const MediaJobTask = "media-job"

// MediaJobPath is the door's route.
const MediaJobPath = "/fleet/media-job"

// mediaInputsDir is the subdirectory of media_dir the extracted inputs live in. It is a directory, so
// GET /fleet/media (bare file names directly in media_dir) can never serve anything inside it.
const mediaInputsDir = "fleet-inputs"

// MediaJobPayload is the POST /fleet/media-job body.
type MediaJobPayload struct {
	JobID    string `json:"job_id"`
	TaskType string `json:"task_type"`
	// Payload is the inner task's payload exactly as POST /fleet/dispatch takes it.
	Payload json.RawMessage `json:"payload"`
	// Bundle is base64 (standard encoding) of a gzip-compressed tar of the input files; BundleSHA256 is
	// the hex sha256 of the decoded bytes. Inputs maps a payload field to a bare file name in the bundle.
	Bundle       string            `json:"bundle,omitempty"`
	BundleSHA256 string            `json:"bundle_sha256,omitempty"`
	Inputs       map[string]string `json:"inputs,omitempty"`
}

// mediaJobTasks are the inner tasks the door carries, and mediaJobFields the payload fields of each that
// may arrive as a file (every other field of every task is plain data).
var mediaJobTasks = []string{"image-gen", ImageEditTask, "video-gen", "animate", "audio-gen", "run-graph"}

type mediaKind int

const (
	kindImage mediaKind = iota
	kindVideo
	kindAudio
)

func (k mediaKind) String() string {
	return [...]string{"an image (PNG, JPEG or WebP)", "a video (MP4, MOV, WebM or MKV)", "audio (WAV, FLAC, MP3, OGG or M4A)"}[k]
}

var mediaJobFields = map[string]map[string]mediaKind{
	"video-gen": {"still": kindImage},
	"animate":   {"ref": kindImage, "driver": kindVideo},
	"audio-gen": {"clone": kindAudio},
	// image-edit: the target and the references (edit_task.go)
	ImageEditTask: editInputFields,
}

// MediaJobBodyCap is the largest body the door reads: the bundle cap in base64 plus room for the rest of
// the payload.
func MediaJobBodyCap(cfg config.Config) int64 {
	return int64(base64.StdEncoding.EncodedLen(int(cfg.EffectiveMediaInputsMaxBytes()))) + 64<<10
}

const mediaJobClosed = "media-job is not open on this node (it needs fleet_media_inputs, fleet_auth_token and a bound media task)"

// mediaJobWindow is how long a token holder's request may take to arrive and be admitted; the server's
// blanket 30 s timeouts would cut a driver video on an ordinary link (the compose-project door's reason).
const mediaJobWindow = 15 * time.Minute

// mediaJobInFlightMax bounds the media-job bodies one node holds in memory at once: ONE, the door's own
// bound, not the stt upload door's (sttUploadInFlightMax, 2). The body (a bundle of up to
// fleet_media_inputs_max_mb, in base64) is read and decoded BEFORE the admission gates, so without a bound N
// concurrent uploads hold N times the peak of one, and a media-job body is far larger than an stt upload's
// (48 MiB of audio): at the 256 MiB default cap one slot holds the base64 body (341.3 MiB) beside the decoded
// bundle (up to 256 MiB), about 0.58 GiB, so two slots would be about 1.17 GiB beside a ComfyUI render. With
// one slot the door's peak is that single figure, the "under about 0.6 GiB" fleet_media_inputs_max_mb
// promises; raising this bound multiplies it. A slot is held from before the first body byte until the job
// is admitted or refused (up to mediaJobWindow on a slow link), so uploads are served one at a time: a caller
// over the bound waits for the slot (a waiter holds a goroutine, not a body); one that waits longer than
// mediaJobSlotWait gets a 503 with Retry-After, which the client of this door (internal/mediaremote) does not
// retry: the call returns a capacity defer and a later call places it again.
const mediaJobInFlightMax = 1

// mediaJobSlotWait is a var only so a test can shorten it.
var mediaJobSlotWait = 30 * time.Second

// handleMediaJob checks the door and the bearer BEFORE reading the body, refuses a body whose declared length
// is over the cap at once (413, before the slot, the body unread), takes one of the node's few in-flight
// slots (held until the job is admitted or refused), then decodes the typed payload and joins the shared
// admission path.
func (s *Server) handleMediaJob(w http.ResponseWriter, r *http.Request) {
	if s.opts.Cfg.FleetAuthToken != "" && !bearerOK(r, s.opts.Cfg.FleetAuthToken) {
		s.refuseBearer(w, r, MediaJobTask)
		return
	}
	if !s.opts.Cfg.MediaInputsAdmissible() {
		writeError(w, http.StatusForbidden, mediaJobClosed)
		return
	}
	if !s.admitsScope(w, r, MediaJobTask) {
		return
	}
	// A body whose declared length is over the cap is refused here, before the slot and without reading it
	// (CT-53). It used to take the one slot first and drain the body up to the cap before answering, so a
	// client that declared 8 GiB and sent 20 bytes held the node's only slot, unanswered, for the whole
	// window. The bearer was checked above, so this is an answer to a token holder only.
	limit := MediaJobBodyCap(s.opts.Cfg)
	if r.ContentLength > limit {
		refuseMediaJobTooLarge(w, limit)
		return
	}
	// A caller that passed the bearer check holds one of the node's media-job slots from before the first
	// body byte until the handler returns, which is every exit: see mediaJobInFlightMax.
	if !s.takeUploadSlot(w, r, s.mediaJobSlots, mediaJobSlotWait, "media jobs") {
		return
	}
	defer func() { <-s.mediaJobSlots }()
	// Only a token holder gets the longer window; everyone else met the blanket timeouts above.
	s.extendRead(w, mediaJobWindow, "the media-job door")
	s.extendWrite(w, mediaJobWindow, "the media-job door")
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("content-type must be application/json (got %q)", ct))
			return
		}
	}
	body, err := readMediaJobBody(r, limit)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			refuseMediaJobTooLarge(w, limit)
			return
		}
		writeError(w, http.StatusBadRequest, "reading media-job body: "+err.Error())
		return
	}
	head, err := decodeMediaJobHead(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "malformed media-job body: "+err.Error())
		return
	}
	s.admit(w, r, dispatchEnvelope{JobID: head.JobID, TaskType: MediaJobTask, Payload: body})
}

// refuseMediaJobTooLarge answers 413 for a body over the cap and ends the connection (Connection: close). The
// body that is being refused is not read, so the connection cannot carry another request, and net/http then
// closes it after its short wait for the client to take the answer instead of draining what it has not read.
func refuseMediaJobTooLarge(w http.ResponseWriter, limit int64) {
	w.Header().Set("Connection", "close")
	writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body too large (limit %d bytes: fleet_media_inputs_max_mb)", limit))
}

// readMediaJobBody reads the whole body into ONE buffer of exactly Content-Length bytes when the client sent
// it (io.ReadAll would grow by doubling, and bytes.Buffer.ReadFrom regrows once fewer than 512 bytes are
// free, either of which leaves garbage the size of the body behind it). After the declared length it probes
// one more byte: a body longer than it declared is refused as too large, as one over the cap is. Over a
// socket that probe finds nothing, because net/http gives a handler exactly Content-Length bytes and reads
// what the client sent past them as its next request; the probe guards a caller that builds the request
// itself (a unit test, a wrapper) with a body that runs past its declared length.
func readMediaJobBody(r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		// The handler refuses a declared-oversize body before it gets here. A caller that gets here anyway
		// has the same typed error the handler maps to 413, without the body being read (draining it up to
		// the cap held the connection for as long as the client took to send it, and a body that ended
		// early returned no error and no bytes).
		return nil, &http.MaxBytesError{Limit: limit}
	}
	if r.ContentLength > 0 {
		buf := make([]byte, r.ContentLength)
		if _, err := io.ReadFull(r.Body, buf); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, errors.New("body shorter than its Content-Length")
			}
			return nil, err
		}
		var probe [1]byte
		n, err := r.Body.Read(probe[:])
		if n > 0 {
			return nil, &http.MaxBytesError{Limit: r.ContentLength}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return buf, nil
	}
	return io.ReadAll(r.Body)
}

// discardJSON accepts any JSON value without copying it: encoding/json hands UnmarshalJSON a slice of the
// input, so decoding a field into this type costs nothing however large the value is.
type discardJSON struct{}

func (*discardJSON) UnmarshalJSON([]byte) error { return nil }

// mediaJobHead is the part of a media-job body the door reads before admission: the job id, plus the other
// fields' presence and types. The bundle and the inner payload are decoded, once, by buildMediaJob.
type mediaJobHead struct {
	JobID        string            `json:"job_id"`
	TaskType     string            `json:"task_type"`
	Payload      discardJSON       `json:"payload"`
	Bundle       bundleHead        `json:"bundle"`
	BundleSHA256 string            `json:"bundle_sha256"`
	Inputs       map[string]string `json:"inputs"`
}

// bundleHead checks that the bundle is a JSON string (or null) and keeps none of it.
type bundleHead struct{}

func (*bundleHead) UnmarshalJSON(b []byte) error {
	if s := bytes.TrimSpace(b); string(s) == "null" || (len(s) >= 2 && s[0] == '"') {
		return nil
	}
	return errors.New("json: cannot unmarshal a non-string into the bundle")
}

// decodeMediaJobHead decodes the body strictly (an unknown top-level key is refused, matched without regard
// to case as the decoder matches a field) WITHOUT materialising the bundle: the keys come from a map whose
// values are discarded, the typed fields from a decode whose bundle and payload are discarded too. The old
// shape (json.Decoder over the body into MediaJobPayload) held the bundle two more times at the same moment.
func decodeMediaJobHead(body []byte) (mediaJobHead, error) {
	var keys map[string]discardJSON
	if err := json.Unmarshal(body, &keys); err != nil {
		return mediaJobHead{}, err
	}
	for k := range keys {
		known := false
		for _, f := range []string{"job_id", "task_type", "payload", "bundle", "bundle_sha256", "inputs"} {
			if strings.EqualFold(k, f) {
				known = true
				break
			}
		}
		if !known {
			return mediaJobHead{}, fmt.Errorf("json: unknown field %q", k)
		}
	}
	var head mediaJobHead
	if err := json.Unmarshal(body, &head); err != nil {
		return mediaJobHead{}, err
	}
	return head, nil
}

// bundleBytes is the bundle field decoded from base64 straight into its bytes: the encoded string is never
// copied (encoding/json passes UnmarshalJSON a slice of the request body), so the node holds the body once
// and the decoded bundle once.
type bundleBytes struct{ raw []byte }

func (b *bundleBytes) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if string(data) == "null" {
		return nil
	}
	if len(data) < 2 || data[0] != '"' || data[len(data)-1] != '"' {
		return errors.New("bundle must be a string")
	}
	enc := data[1 : len(data)-1]
	if bytes.IndexByte(enc, '\\') >= 0 {
		// An escaped string (a client that writes "\/" for "/"): rare, so the one copy is fine.
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		raw, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return fmt.Errorf("bundle is not base64: %w", err)
		}
		b.raw = raw
		return nil
	}
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(enc)))
	n, err := base64.StdEncoding.Decode(raw, enc)
	if err != nil {
		return fmt.Errorf("bundle is not base64: %w", err)
	}
	b.raw = raw[:n]
	return nil
}

// mediaJobWire is MediaJobPayload as the node decodes it for the build.
type mediaJobWire struct {
	JobID        string            `json:"job_id"`
	TaskType     string            `json:"task_type"`
	Payload      json.RawMessage   `json:"payload"`
	Bundle       bundleBytes       `json:"bundle"`
	BundleSHA256 string            `json:"bundle_sha256"`
	Inputs       map[string]string `json:"inputs"`
}

// buildMediaJob turns an admitted payload into the inner task's request: the bundle is checked against
// its declared sha256, extracted into a fresh directory, every input is sniffed, each input field of the
// inner payload is rewritten to the extracted path, and the SAME builder /fleet/dispatch uses builds the
// request. The returned cleanup runs the inner cleanup and removes the directory; the server runs it when
// the job ends, and on every refusal before that.
func buildMediaJob(ctx context.Context, v *mediaView, loopbackListener bool, payload json.RawMessage) (core.Request, func(), error) {
	cfg := v.cfg
	noop := func() {}
	if !cfg.MediaInputsAdmissible() {
		return core.Request{}, noop, errors.New(mediaJobClosed)
	}
	// The bundle is decoded from base64 straight out of the payload into its bytes (bundleBytes): the
	// encoded string is never copied, so this is the only full-size copy the build makes.
	var in mediaJobWire
	if err := json.Unmarshal(payload, &in); err != nil {
		return core.Request{}, noop, fmt.Errorf("media-job payload: %w", err)
	}
	task := strings.TrimSpace(in.TaskType)
	if !containsString(mediaJobTasks, task) {
		return core.Request{}, noop, fmt.Errorf("media-job payload: task_type %q is not one of %s", in.TaskType, strings.Join(mediaJobTasks, ", "))
	}
	if !taskConfiguredIn(v, task, loopbackListener) {
		if nre := mediaRouteNotReady(v, task); nre != nil {
			return core.Request{}, noop, nre
		}
		return core.Request{}, noop, fmt.Errorf("media-job payload: %s is not configured on this node (supported: %s)", task, strings.Join(supportedTasksIn(v, loopbackListener), ", "))
	}
	inner := map[string]json.RawMessage{}
	if len(in.Payload) > 0 && string(in.Payload) != "null" {
		if err := json.Unmarshal(in.Payload, &inner); err != nil {
			return core.Request{}, noop, fmt.Errorf("media-job payload: payload must be a JSON object: %w", err)
		}
	}
	fields := mediaJobFields[task]
	for name, file := range in.Inputs {
		if _, ok := fields[name]; !ok {
			return core.Request{}, noop, fmt.Errorf("media-job payload: %q is not an input file of %s (allowed: %s)", name, task, allowedFieldList(fields))
		}
		if err := checkInputName(file); err != nil {
			return core.Request{}, noop, fmt.Errorf("media-job payload: inputs[%q]: %w", name, err)
		}
	}
	// A file field the payload fills in by itself would be a node-local path read: this door carries
	// bytes, never paths, so a field is either shipped in the bundle or left out. The inner builders
	// decode field names without regard to case ("Still" fills still), so the guard matches the same
	// way: a key that names a file field in ANY casing is refused when the field is not shipped, and
	// dropped (the shipped file replaces it) when it is, so no spelling reaches the builder as a path.
	for key, val := range inner {
		for name := range fields {
			if !strings.EqualFold(key, name) {
				continue
			}
			if _, shipped := in.Inputs[name]; shipped {
				delete(inner, key)
			} else if !isAbsentJSON(val) && string(val) != `""` {
				return core.Request{}, noop, fmt.Errorf("media-job payload: payload.%s names a path on this node; ship the file in the bundle (inputs) or use /fleet/dispatch", key)
			}
			break
		}
	}
	if len(in.Inputs) == 0 && (len(in.Bundle.raw) > 0 || in.BundleSHA256 != "") {
		return core.Request{}, noop, errors.New("media-job payload: a bundle needs inputs naming the files the payload reads")
	}
	if len(in.Inputs) > 0 && len(in.Bundle.raw) == 0 {
		return core.Request{}, noop, errors.New("media-job payload: inputs name files but the payload carries no bundle")
	}

	cleanup := noop
	if len(in.Inputs) > 0 {
		raw := in.Bundle.raw
		max := cfg.EffectiveMediaInputsMaxBytes()
		if int64(len(raw)) > max {
			return core.Request{}, noop, fmt.Errorf("media-job payload: the bundle is %d bytes, over fleet_media_inputs_max_mb", len(raw))
		}
		sum := sha256.Sum256(raw)
		if !strings.EqualFold(in.BundleSHA256, hex.EncodeToString(sum[:])) {
			return core.Request{}, noop, errors.New("media-job payload: bundle_sha256 does not match the bundle")
		}
		base := filepath.Join(cfg.MediaDir, mediaInputsDir)
		if err := os.MkdirAll(base, 0o755); err != nil {
			return core.Request{}, noop, nodeSideError{fmt.Errorf("media-job: %w", err)}
		}
		dir, err := os.MkdirTemp(base, "in-")
		if err != nil {
			return core.Request{}, noop, nodeSideError{fmt.Errorf("media-job: %w", err)}
		}
		removeDir := func() {
			if rerr := os.RemoveAll(dir); rerr != nil {
				log.Printf("fleet: media-job: removing %s: %v (the startup sweep retries it)", dir, rerr)
			}
		}
		lim := composebundle.Limits{MaxFiles: mediaJobMaxFiles(task), MaxFileBytes: max, MaxTotal: max}
		if err := composebundle.Extract(raw, dir, lim); err != nil {
			removeDir()
			if errors.Is(err, composebundle.ErrIO) {
				return core.Request{}, noop, nodeSideError{fmt.Errorf("media-job: unpacking the bundle on this node: %w", err)}
			}
			return core.Request{}, noop, fmt.Errorf("media-job bundle refused: %w", err)
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			removeDir()
			return core.Request{}, noop, nodeSideError{fmt.Errorf("media-job: %w", err)}
		}
		names := make([]string, 0, len(in.Inputs))
		for name := range in.Inputs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			path, err := inputFile(abs, in.Inputs[name])
			if err == nil {
				err = sniffMedia(path, fields[name])
			}
			if err != nil {
				removeDir()
				return core.Request{}, noop, fmt.Errorf("media-job bundle refused: inputs[%q] (%s): %w", name, in.Inputs[name], err)
			}
			enc, _ := json.Marshal(path)
			inner[name] = enc
		}
		cleanup = removeDir
	}
	if task == ImageEditTask {
		if err := foldEditImages(inner, in.Inputs); err != nil {
			cleanup()
			return core.Request{}, noop, err
		}
	}

	rewritten, err := json.Marshal(inner)
	if err != nil {
		cleanup()
		return core.Request{}, noop, fmt.Errorf("media-job payload: %w", err)
	}
	var req core.Request
	var innerCleanup func()
	if task == ImageEditTask {
		// image-edit is built only here (buildRequestIn refuses it on /fleet/dispatch): its recipe is compared before anything else.
		req, innerCleanup, err = buildImageEdit(ctx, cfg, rewritten)
	} else {
		req, innerCleanup, err = buildRequestIn(ctx, v, loopbackListener, task, rewritten)
	}
	if err != nil {
		innerCleanup()
		cleanup()
		return core.Request{}, noop, err
	}
	// The render is written under a stem of the door's own choosing, never the pipeline's <task>-<hash8>
	// (which the /fleet/dispatch lane shares): GET /fleet/media then tells a media-job render by
	// its name alone and serves it only to a bearer holder (media_gate.go). The renders are made from the
	// caller's private input files, so they must not be readable by whoever learns a name.
	if out, oerr := mediaJobOutputPath(cfg, task, req.Params); oerr != nil {
		innerCleanup()
		cleanup()
		return core.Request{}, noop, nodeSideError{fmt.Errorf("media-job: %w", oerr)}
	} else if out != "" {
		if req.Params == nil {
			req.Params = map[string]any{}
		}
		req.Params["out"] = out
	}
	return req, func() {
		innerCleanup()
		cleanup()
	}, nil
}

// mediaJobOutputExt is the extension the pipeline gives a render of task when no `out` is named. "" for a
// task whose outputs the door cannot name: run-graph writes whatever files its graph names, takes no input
// file through this door, and so renders nothing from the caller's private bytes.
func mediaJobOutputExt(task string, params map[string]any) string {
	switch task {
	case "image-gen", ImageEditTask:
		return "png"
	case "video-gen", "animate":
		return "mp4"
	case "audio-gen":
		if kind, _ := params["kind"].(string); strings.EqualFold(strings.TrimSpace(kind), "music") {
			return "flac"
		}
		return "wav"
	}
	return ""
}

// mediaJobOutputPath is the output file a media-job render is given: mediajob-<16 hex>.<ext> directly under
// media_dir. "" when the node has no media_dir or the task's outputs are not named by `out`.
func mediaJobOutputPath(cfg config.Config, task string, params map[string]any) (string, error) {
	ext := mediaJobOutputExt(task, params)
	if ext == "" || strings.TrimSpace(cfg.MediaDir) == "" {
		return "", nil
	}
	if err := os.MkdirAll(cfg.MediaDir, 0o755); err != nil {
		return "", err
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return filepath.Join(cfg.MediaDir, mediaJobOutputPrefix+hex.EncodeToString(b[:])+"."+ext), nil
}

func containsString(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func allowedFieldList(fields map[string]mediaKind) string {
	if len(fields) == 0 {
		return "none: this task reads no input file"
	}
	names := make([]string, 0, len(fields))
	for n := range fields {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// checkInputName refuses a bundle file name that is not one plain name: no separator, no drive or stream
// colon, no NUL, never "." or "..".
func checkInputName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:\x00") {
		return fmt.Errorf("%q is not a bare file name", name)
	}
	return nil
}

// inputFile resolves a bare name to a regular file directly inside dir: never a directory, a symlink or
// anything the name could climb out through.
func inputFile(dir, name string) (string, error) {
	if err := checkInputName(name); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if filepath.Dir(path) != dir {
		return "", fmt.Errorf("%q is not directly inside the bundle", name)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", errors.New("the bundle holds no such file")
		}
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	return path, nil
}

// sniffMedia reads the file's first bytes and refuses one whose magic does not match the field's kind.
func sniffMedia(path string, kind mediaKind) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 16)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return err
	}
	if !magicMatches(head[:n], kind) {
		return fmt.Errorf("the file is not %s (its first bytes match no accepted format)", kind)
	}
	return nil
}

func magicMatches(b []byte, kind mediaKind) bool {
	has := func(off int, s string) bool { return len(b) >= off+len(s) && string(b[off:off+len(s)]) == s }
	riff := func(form string) bool { return has(0, "RIFF") && has(8, form) }
	switch kind {
	case kindImage:
		return has(0, "\x89PNG\r\n\x1a\n") || has(0, "\xff\xd8\xff") || riff("WEBP")
	case kindVideo:
		return has(4, "ftyp") || has(0, "\x1a\x45\xdf\xa3")
	case kindAudio:
		return riff("WAVE") || has(0, "fLaC") || has(0, "ID3") || has(0, "OggS") || has(4, "ftyp") ||
			(len(b) >= 2 && b[0] == 0xff && b[1]&0xe0 == 0xe0)
	}
	return false
}

// SweepOrphanedInputDirs removes extracted media inputs no job holds any more: fleet-serve calls it at
// startup, so a crash never leaves them for good. Only directories older than the longest media timeout
// plus an hour go, so a second process sharing the media dir keeps the ones it is rendering from. Every
// failure is collected and none stops the rest of the sweep.
func SweepOrphanedInputDirs(cfg config.Config, now time.Time) (swept int, err error) {
	dir := filepath.Join(cfg.MediaDir, mediaInputsDir)
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return 0, nil
		}
		return 0, fmt.Errorf("sweep %s: %w", mediaInputsDir, rerr)
	}
	maxAge := longestMediaTimeout(cfg) + time.Hour
	var failures []error
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "in-") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			failures = append(failures, fmt.Errorf("sweep %s: %s: %w", mediaInputsDir, e.Name(), ierr))
			continue
		}
		if now.Sub(info.ModTime()) < maxAge {
			continue
		}
		if rmErr := os.RemoveAll(filepath.Join(dir, e.Name())); rmErr != nil {
			failures = append(failures, fmt.Errorf("sweep %s: %s: %w", mediaInputsDir, e.Name(), rmErr))
			continue
		}
		swept++
	}
	return swept, errors.Join(failures...)
}

// longestMediaTimeout is the longest wall any media task of this config may run (the timeout keys the
// runners honor, with their shipped defaults when a key is unset).
func longestMediaTimeout(cfg config.Config) time.Duration {
	longest := 0
	for _, sec := range []int{
		orDefault(cfg.ImageGenTimeoutSec, 720), orDefault(cfg.VideoGenTimeoutSec, 1500),
		orDefault(cfg.AnimateGenTimeoutSec, 1800), orDefault(cfg.AudioGenTimeoutSec, 720),
	} {
		if sec > longest {
			longest = sec
		}
	}
	return time.Duration(longest) * time.Second
}

func orDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}
