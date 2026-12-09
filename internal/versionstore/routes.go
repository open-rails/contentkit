package versionstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/pglock"
	"github.com/open-rails/contentkit/media/layout"
	versions "github.com/open-rails/contentkit/media/versions"
)

func init() { httpapi.Register(httpapi.Versions, routes) }

type errorReply struct {
	Error       string     `json:"error"`
	Code        string     `json:"code"`
	RetryAfter  int        `json:"retry_after,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	AvailableAt *time.Time `json:"available_at,omitempty"`
}

var routes = []httpapi.Route[handler]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/versions/{id}/page-notices", Resource: "reader", Auth: httpapi.Editor, Perm: string(access.ContentWrite),
		Doc: "Editors: the version's undismissed notes about automatic page changes: pages removed as blank, duplicate or covered by a two-page spread, and archives reordered into natural name order. They never block saving or publishing.", Responses: []httpapi.Reply{httpapi.OK(versions.PageNotices{})}, Errors: []string{httpapi.CodeNotFound, httpapi.CodeForbidden}}, Serve: httpapi.H(handler.notices)},
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/versions/{id}/page-notices/{notice}/dismiss", Resource: "reader", Auth: httpapi.Editor, Perm: string(access.ContentWrite),
		Doc: "Editors: hides a current page notice; repeating it changes nothing.", Responses: []httpapi.Reply{httpapi.NoContent}, Errors: []string{httpapi.CodeNotFound, httpapi.CodeForbidden}}, Serve: httpapi.H(handler.dismissNotice)},
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/versions/{id}/page-notices/{notice}/restore", Resource: "reader", Auth: httpapi.Editor, Perm: string(access.ContentWrite),
		Doc: "Editors: puts a removed-pages notice's pages back in their original positions and clears the notice.", Responses: []httpapi.Reply{httpapi.OK(versions.PageNotices{})}, Errors: []string{httpapi.CodeInvalidRequest, httpapi.CodeNotFound, httpapi.CodeForbidden}}, Serve: httpapi.H(handler.restoreNotice)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/contents/{id}/reader", Resource: "reader", Auth: httpapi.Public,
		Doc: "The reader plan of the version a content item (id is its id or code) opens for the viewer, the one GET /contents/{id} with the same v and language selects: its segments with their release state, the canonical version item for released spans, the public preview pages of a locked version, playback and reader metadata, and the signed read of its first page window. 202 while that version has no current publication; 404 for content the viewer does not see.",
		Query: []httpapi.Param{httpapi.Text("v", "a version id or code (the page's ?v=), opened when the viewer sees it live or edits it; else the language's default"),
			httpapi.Text("language", "the language whose default version opens; the site's first language, then any, when it has none")},
		Responses: []httpapi.Reply{httpapi.OK(versions.ReaderPlan{}), httpapi.Accepted(versions.Pending{})}, Errors: []string{httpapi.CodeNotFound}},
		Serve: httpapi.H(handler.plan)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/versions/{id}/reader", Resource: "reader", Auth: httpapi.Public,
		Doc:       "The reader plan of a version, named by its id, as GET /contents/{id}/reader serves the version a content opens: its segments with their release state, its previews, playback and reader metadata, and the signed read of its first page window. 202 while it has no current publication; 404 for a version the viewer does not see.",
		Responses: []httpapi.Reply{httpapi.OK(versions.ReaderPlan{}), httpapi.Accepted(versions.Pending{})}, Errors: []string{httpapi.CodeNotFound}},
		Serve: httpapi.H(handler.versionPlan)},
	{Spec: httpapi.Spec{Method: httpapi.PUT, Path: "/versions/{id}/reader", Resource: "reader", Auth: httpapi.Editor, Perm: string(access.ContentWrite),
		Doc:       "Sets a version's reader metadata (editors and staff): anchors and audio cues on its pages and audio uploads.",
		Request:   versions.ReaderMeta{},
		Responses: []httpapi.Reply{httpapi.NoContent}},
		Serve: httpapi.H(handler.setMeta)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/versions/{id}/download", Resource: "reader", Auth: httpapi.Public,
		Doc:       "Grants a version's download, what its kind's download serves (its pages' masters as a ZIP, or its downloadable upload's master, the original under the identity recipe), as the host's download policy allows and names, charged to the viewer's download quota: a FileDownload whose short-lived URL, the archive transfer route relative to this one, streams it as an attachment. Includes only the released, download-authorized pages in manifest order. 202 while it is prepared; 404 for a version deleted or hidden from the viewer; 403 download_unavailable with the policy's reason and available_at; 409 no_download when the version has nothing to serve.",
		Responses: []httpapi.Reply{httpapi.OK(versions.FileDownload{}), httpapi.Accepted(versions.Pending{})},
		Errors:    []string{httpapi.CodeForbidden, versions.CodeDownloadUnavailable, httpapi.CodeRateLimited, versions.CodeNoDownload}},
		Serve: httpapi.H(handler.download)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/versions/{id}/archive", Resource: "reader", Auth: httpapi.Public,
		Doc:       "Streams the ZIP or exact configured single file a download granted after repeating access, publication, chapter and policy checks, reading masters where they are stored: internal originals and HostOnly renditions never gain a gateway URL. An unwatermarked download is the same bytes for its revision (Content-Length, ETag, ranges) and cached privately; a watermarked ZIP is marked and zipped anew for each request and never cached (private, no-store). Signed editor authority and token-tier claims delegate only this transfer until ticket expiry, like a private media URL. 404 for an expired, stale or foreign ticket, and at once for a version deleted or hidden from its viewer, never 202.",
		Query:     []httpapi.Param{httpapi.Text("for", "the viewer the ticket is for"), httpapi.Text("account", "the bound account in this tenant"), httpapi.Text("account_set", "signed tenant membership presence: true or false"), httpapi.Text("kind", "the viewer subject kind"), httpapi.Text("editor", "signed exact-transfer editor capability: true or false"), httpapi.Text("claims", "signed configured token-tier claims as a JSON string array"), httpapi.Text("mark", "the pages to mark, from 1: 3,5,7"), httpapi.Text("name", "the attachment file name"), httpapi.Text("file", "true for a signed exact single-file transfer"), httpapi.Text("revision", "the exact ordered source revision"), httpapi.Text("pages", "the exact authorized ZIP page count"), httpapi.Text("ticket", "the download's ticket")},
		Responses: []httpapi.Reply{httpapi.OK(httpapi.Stream{ContentType: "application/zip"}), httpapi.OK(httpapi.Stream{ContentType: "application/octet-stream"}), httpapi.Accepted(versions.Pending{})},
		Errors:    []string{httpapi.CodeForbidden, versions.CodeDownloadUnavailable, versions.CodeNoDownload}},
		Serve: httpapi.H(handler.archive)},
}

// Handler serves the versions module's routes, each behind its tier's gate.
func (s *Service) Handler(a auth.Authenticator, log *slog.Logger) (http.Handler, error) {
	if err := gate.Check(a); err != nil {
		return nil, err
	}
	if log == nil {
		log = s.o.Logger
	}
	mux := http.NewServeMux()
	httpapi.Mount(mux, (&gate.Gate{Auth: a, Log: log}).Guard, handler{s, log}, routes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(entitlement.WithMemo(r.Context())))
	}), nil
}

type handler struct {
	s   *Service
	log *slog.Logger
}

// target is the version the route's id names, with its parent.
func (h handler) target(r *http.Request) (versions.Target, error) {
	return h.s.targetOf(r.Context(), h.s.o.Pool, r.PathValue("id"))
}

func (h handler) plan(w http.ResponseWriter, r *http.Request) {
	t, found, err := h.s.o.Editions.Edition(r, r.PathValue("id"), r.URL.Query().Get("v"))
	if err == nil && !found {
		err = ErrNotFound
	}
	h.servePlan(w, r, t, err)
}

func (h handler) versionPlan(w http.ResponseWriter, r *http.Request) {
	t, err := h.target(r)
	h.servePlan(w, r, t, err)
}

func (h handler) servePlan(w http.ResponseWriter, r *http.Request, t versions.Target, err error) {
	w.Header().Set("Cache-Control", "private, no-store")
	var plan *versions.ReaderPlan
	if err == nil {
		plan, err = h.s.Plan(r.Context(), gate.Actor(r.Context()), t)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.s.signFirstWindow(r, h.log, plan)
	if plan.Read != nil && plan.Read.Cookie != nil {
		http.SetCookie(w, plan.Read.Cookie)
	}
	writeJSON(w, http.StatusOK, plan)
}

func (h handler) setMeta(w http.ResponseWriter, r *http.Request) {
	var rm versions.ReaderMeta
	if err := decode(r, &rm); err != nil {
		h.fail(w, r, err)
		return
	}
	t, err := h.target(r)
	if err == nil {
		err = h.s.SetReaderMeta(r.Context(), gate.Actor(r.Context()), t, rm)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h handler) notices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var out versions.PageNotices
	t, err := h.target(r)
	if err == nil {
		out, err = h.s.PageNotices(r.Context(), gate.Actor(r.Context()), t)
	}
	h.replyNotices(w, r, out, err)
}

func (h handler) dismissNotice(w http.ResponseWriter, r *http.Request) {
	t, err := h.target(r)
	if err == nil {
		err = h.s.DismissPageNotice(r.Context(), gate.Actor(r.Context()), t, r.PathValue("notice"))
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h handler) restoreNotice(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var out versions.PageNotices
	t, err := h.target(r)
	if err == nil {
		out, err = h.s.RestorePageNotice(r.Context(), gate.Actor(r.Context()), t, r.PathValue("notice"))
	}
	h.replyNotices(w, r, out, err)
}

func (h handler) replyNotices(w http.ResponseWriter, r *http.Request, out versions.PageNotices, err error) {
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if out.Cookie != nil {
		http.SetCookie(w, out.Cookie)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h handler) download(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var d *versions.FileDownload
	t, err := h.target(r)
	if err == nil {
		d, err = h.s.Download(r.Context(), gate.Actor(r.Context()), t)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (h handler) archive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	q := r.URL.Query()
	var claims []string
	if raw := q.Get("claims"); raw != "" {
		if json.Unmarshal([]byte(raw), &claims) != nil {
			h.fail(w, r, ErrNotFound)
			return
		}
	}
	pages := 0
	var err error
	if q.Get("pages") != "" {
		pages, err = strconv.Atoi(q.Get("pages"))
	}
	if err != nil || pages < 0 {
		h.fail(w, r, ErrNotFound)
		return
	}
	a, err := h.s.Archive(r.Context(), versions.ArchiveRequest{Version: r.PathValue("id"), Viewer: q.Get("for"), Account: q.Get("account"), AccountSet: q.Get("account_set") == "true", Kind: auth.SubjectKind(q.Get("kind")), Editor: q.Get("editor") == "true", Claims: claims, Mark: q.Get("mark"), Name: q.Get("name"), Revision: q.Get("revision"), Pages: pages, File: q.Get("file") == "true", Ticket: q.Get("ticket")})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	hdr := w.Header()
	hdr.Set("Content-Type", a.Type)
	hdr.Set("Content-Disposition", layout.Attachment(a.Name))
	// The request is read and the body may outlast a host server's
	// ReadTimeout or WriteTimeout: neither may cut the download.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	if a.Marked() {
		// Watermarked: marked and zipped anew for this request, with no
		// length, validator or ranges; no cache, shared or private, keeps it.
		hdr.Set("CDN-Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
	} else {
		// The same revision is the same bytes: the viewer's cache may keep
		// it and a client may resume it. The URL is the viewer's ticket.
		hdr.Set("Cache-Control", "private, max-age=31536000, immutable")
		hdr.Set("CDN-Cache-Control", "no-store")
		hdr.Set("ETag", `"`+a.Revision+`"`)
		hdr.Set("Accept-Ranges", "bytes")
		start, end, partial, ok := byteRange(r.Header.Get("Range"), a.Size)
		if r.Header.Get("If-Range") != "" && r.Header.Get("If-Range") != `"`+a.Revision+`"` {
			partial = false
		}
		if !ok {
			hdr.Set("Content-Range", "bytes */"+strconv.FormatInt(a.Size, 10))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if partial {
			hdr.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, a.Size))
			hdr.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
			w.WriteHeader(http.StatusPartialContent)
			if r.Method == http.MethodHead {
				return
			}
			if _, err := a.WriteRange(w, start, end); err != nil && r.Context().Err() == nil {
				h.log.ErrorContext(r.Context(), "versions: archive range failed", "version", r.PathValue("id"), "error", err)
				panic(http.ErrAbortHandler)
			}
			return
		}
		hdr.Set("Content-Length", strconv.FormatInt(a.Size, 10))
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		return
	}
	if _, err := a.WriteTo(w); err != nil {
		if r.Context().Err() == nil {
			h.log.ErrorContext(r.Context(), "versions: archive stream failed", "version", r.PathValue("id"), "error", err)
		}
		// Headers may already be sent. Terminate the transport so clients see
		// an incomplete transfer instead of a successful truncated ZIP.
		panic(http.ErrAbortHandler)
	}
}

// byteRange parses a single "bytes=a-b" range of a size-byte body: partial
// for a satisfiable range, ok false for an unsatisfiable one. Anything else
// (none, several, malformed) serves the whole body.
func byteRange(header string, size int64) (start, end int64, partial, ok bool) {
	spec, found := strings.CutPrefix(header, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, size - 1, false, true
	}
	a, b, found := strings.Cut(spec, "-")
	if !found {
		return 0, size - 1, false, true
	}
	switch {
	case a == "":
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, size - 1, false, true
		}
		return max(0, size-n), size - 1, true, true
	default:
		s, err := strconv.ParseInt(a, 10, 64)
		if err != nil || s < 0 {
			return 0, size - 1, false, true
		}
		if s >= size {
			return 0, 0, false, false
		}
		e := size - 1
		if b != "" {
			if e, err = strconv.ParseInt(b, 10, 64); err != nil || e < s {
				return 0, size - 1, false, true
			}
			e = min(e, size-1)
		}
		return s, e, true, true
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, httpapi.BodyError(err))
	}
	return nil
}

func (h handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	w.Header().Set("Cache-Control", "no-store")
	var quota *versions.QuotaError
	var unavailable *versions.UnavailableError
	switch {
	case errors.Is(err, pglock.ErrContended):
		writeJSON(w, http.StatusServiceUnavailable, errorReply{Error: "content is busy; retry", Code: httpapi.CodeUnavailable})
	case errors.Is(err, entitlement.ErrUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, errorReply{Error: httpapi.Message(httpapi.CodeUnavailable), Code: httpapi.CodeUnavailable})
	case errors.Is(err, ErrNotReady):
		writeJSON(w, http.StatusAccepted, versions.Pending{Status: "pending"})
	case errors.As(err, &quota):
		retry := max(1, int(math.Ceil(quota.RetryAfter.Seconds())))
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeJSON(w, http.StatusTooManyRequests, errorReply{Error: "download quota reached", Code: httpapi.CodeRateLimited, RetryAfter: retry})
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorReply{Error: "not found", Code: httpapi.CodeNotFound})
	case errors.As(err, &unavailable):
		writeJSON(w, http.StatusForbidden, errorReply{Error: httpapi.Message(versions.CodeDownloadUnavailable), Code: versions.CodeDownloadUnavailable,
			Reason: unavailable.Reason, AvailableAt: unavailable.AvailableAt})
	case errors.Is(err, ErrNoDownload):
		writeJSON(w, http.StatusConflict, errorReply{Error: httpapi.Message(versions.CodeNoDownload), Code: versions.CodeNoDownload})
	case errors.Is(err, ErrForbidden):
		writeJSON(w, http.StatusForbidden, errorReply{Error: "not allowed", Code: httpapi.CodeForbidden})
	case errors.Is(err, ErrInvalid):
		writeJSON(w, http.StatusBadRequest, errorReply{Error: httpapi.Rule(err, httpapi.CodeInvalidRequest), Code: httpapi.CodeInvalidRequest})
	default:
		h.log.ErrorContext(r.Context(), "versions: request failed", "path", r.URL.Path, "error", err)
		writeJSON(w, http.StatusInternalServerError, errorReply{Error: "internal error", Code: httpapi.CodeInternal})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
