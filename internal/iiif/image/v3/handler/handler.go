// Package handler implements the IIIF Image API 3.0 HTTP surface.
//
// Routes:
//
//   - GET {prefix}/{id}            → 303 redirect to {prefix}/{id}/info.json
//   - GET {prefix}/{id}/info.json  → image information document
//   - GET {prefix}/{id}/{region}/{size}/{rotation}/{quality}.{format}
//     → encoded derivative
package handler

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	gv "github.com/davidbyttow/govips/v2/vips"
	"github.com/libops/triplet/internal/cache"
	"github.com/libops/triplet/internal/cors"
	"github.com/libops/triplet/internal/iiif/image/v3/parse"
	"github.com/libops/triplet/internal/iiif/image/v3/pipeline"
	"github.com/libops/triplet/internal/iiif/image/v3/types"
	"github.com/libops/triplet/internal/redact"
	"github.com/libops/triplet/internal/storage"
	tvips "github.com/libops/triplet/internal/vips"
)

// Handler serves the Image API 3.0 surface mounted at Prefix.
type Handler struct {
	prefix            string
	publicBaseURL     string
	src               storage.Opener
	pipeline          *pipeline.Pipeline
	derivativeCache   cache.Store
	cors              cors.Policy
	invalidationToken string
	invalidationCIDRs []*net.IPNet
	trustedProxies    []*net.IPNet
	infoCacheEnabled  bool
	infoCacheMu       sync.RWMutex
	infoCache         map[string]cachedDimensions
	infoLimits        types.Limits
	infoMetadata      types.InfoMetadata
	maxSourcePixels   int64
	maxSourceBytes    int64
	vipsLimiter       *tvips.Limiter
	logger            *slog.Logger
}

// sourceInfo is what info.json needs from the source image.
type sourceInfo struct {
	width, height int
	mmPerPixel    float64 // 0 when the source declares no resolution
	rights        string
}

type cachedDimensions struct {
	sourceInfo
	size    int64
	modTime time.Time
	version string
}

const (
	profileLinkHeader   = `<http://iiif.io/api/image/3/level2.json>;rel="profile"`
	exposeHeaders       = "Content-Length, Content-Type, ETag, Link, X-Cache"
	maxInfoCacheEntries = 4096
)

// New constructs an Image API handler.
//
// derivCache may be nil to disable derivative caching.
func New(prefix, publicBaseURL string, src storage.Opener, pipe *pipeline.Pipeline, derivCache cache.Store, allowedOrigins []string, invalidationToken string, invalidationCIDRs, trustedProxies []*net.IPNet, infoLimits types.Limits, infoMetadata types.InfoMetadata, infoCacheEnabled bool, maxSourcePixels, maxSourceBytes int64, maxConcurrentTransforms int, logger *slog.Logger) *Handler {
	if derivCache == nil {
		derivCache = cache.Noop{}
	}
	vipsLimiter := tvips.NewLimiter(maxConcurrentTransforms)
	if pipe != nil {
		pipe.SetLimiter(vipsLimiter)
	}
	return &Handler{
		prefix:            strings.TrimRight(prefix, "/"),
		publicBaseURL:     strings.TrimRight(publicBaseURL, "/"),
		src:               src,
		pipeline:          pipe,
		derivativeCache:   derivCache,
		cors:              cors.New(allowedOrigins, exposeHeaders),
		invalidationToken: invalidationToken,
		invalidationCIDRs: invalidationCIDRs,
		trustedProxies:    trustedProxies,
		infoCacheEnabled:  infoCacheEnabled,
		infoCache:         map[string]cachedDimensions{},
		infoLimits:        infoLimits,
		infoMetadata:      infoMetadata,
		maxSourcePixels:   maxSourcePixels,
		maxSourceBytes:    maxSourceBytes,
		vipsLimiter:       vipsLimiter,
		logger:            logger,
	}
}

// Register attaches the handler to mux at the configured prefix.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle(h.prefix+"/", h)
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if ok := h.maybeServeCacheInvalidation(w, r); ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r = r.WithContext(storage.ContextWithAuthHeaders(r.Context(), r.Header))
	path := r.URL.EscapedPath()
	rest := strings.TrimPrefix(path, h.prefix)
	req, err := parse.Parse(rest)
	if err != nil {
		h.logger.Debug("parse request", "path", redact.Path(path), "err", err)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	h.cors.SetHeaders(w, r)

	switch req.Kind {
	case parse.KindBase:
		target := h.prefix + "/" + escapeIdentifierPathSegment(req.Identifier) + "/info.json"
		http.Redirect(w, r, target, http.StatusSeeOther)
	case parse.KindInfo:
		h.serveInfo(w, r, req.Identifier)
	case parse.KindImage:
		h.serveImage(w, r, req)
	}
}

func (h *Handler) serveInfo(w http.ResponseWriter, r *http.Request, identifier string) {
	src, err := h.readSourceInfo(r.Context(), identifier)
	if err != nil {
		if errors.Is(err, pipeline.ErrBusy) {
			writeError(w, http.StatusServiceUnavailable, "server busy")
			return
		}
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "identifier not found")
			return
		}
		if errors.Is(err, storage.ErrForbidden) {
			writeError(w, http.StatusForbidden, "identifier forbidden")
			return
		}
		if errors.Is(err, pipeline.ErrBadRequest) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, pipeline.ErrUnsupportedSource) {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported source image")
			return
		}
		h.logger.Error("read image dimensions", "identifier", redact.Identifier(identifier), "identifier_hash", redact.Hash(identifier), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read image")
		return
	}

	info := types.BuildLevel2Info(
		h.publicBaseURL+h.prefix+"/"+escapeIdentifierPathSegment(identifier),
		src.width, src.height,
		h.infoLimits,
	)
	doc := types.InfoDocument{Info: info}
	if src.rights != "" {
		doc.Rights = &src.rights
	}
	if src.mmPerPixel > 0 {
		doc = doc.WithPhysicalDimensions(src.mmPerPixel)
	}

	w.Header().Set("Content-Type", `application/ld+json;profile="`+types.Context+`"`)
	w.Header().Add("Link", profileLinkHeader)
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		h.logger.Warn("write info.json", "identifier", redact.Identifier(identifier), "identifier_hash", redact.Hash(identifier), "err", err)
	}
}

func (h *Handler) serveImage(w http.ResponseWriter, r *http.Request, req parse.Request) {
	w.Header().Add("Link", "<"+h.canonicalImageURL(req)+`>;rel="canonical"`)
	w.Header().Add("Link", profileLinkHeader)

	meta, err := h.sourceMeta(r.Context(), req.Identifier)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "identifier not found")
			return
		}
		if errors.Is(err, storage.ErrForbidden) {
			writeError(w, http.StatusForbidden, "identifier forbidden")
			return
		}
		h.logger.Error("read image metadata", "identifier", redact.Identifier(req.Identifier), "identifier_hash", redact.Hash(req.Identifier), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read image")
		return
	}
	key, cacheable := derivativeKey(req, meta)
	etag := ""
	contentType := contentTypeForFormat(req.Format)
	if cacheable {
		if h.invalidationToken != "" {
			if version := h.derivativeInvalidationVersion(r.Context(), req.Identifier); version != "" {
				key += "#invalidate=" + version
			}
		}
		etag = derivativeETag(key)
		w.Header().Set("ETag", etag)
		if ifNoneMatchMatches(r.Header.Values("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}

		if rc, entry, err := h.derivativeCache.Get(r.Context(), key); err == nil {
			defer rc.Close()
			if entry.ContentType != "" {
				w.Header().Set("Content-Type", entry.ContentType)
			} else {
				w.Header().Set("Content-Type", contentType)
			}
			if entry.Size > 0 {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", entry.Size))
			}
			w.Header().Set("X-Cache", "hit")
			if r.Method == http.MethodHead {
				return
			}
			if _, err := io.Copy(w, rc); err != nil {
				h.logger.Warn("write cached derivative", "err", err)
			}
			return
		} else if !errors.Is(err, cache.ErrMiss) {
			h.logger.Warn("derivative cache get", "cache_key_hash", redact.Hash(key), slog.Any("err", err))
		}
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Cache", "miss")

	tmp, err := os.CreateTemp("", "triplet-derivative-*")
	if err != nil {
		h.logger.Error("create derivative temp file", "identifier", redact.Identifier(req.Identifier), "identifier_hash", redact.Hash(req.Identifier), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to prepare response")
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	result, err := h.pipeline.Transform(r.Context(), req, tmp)
	if err != nil {
		if errors.Is(err, pipeline.ErrBusy) {
			writeError(w, http.StatusServiceUnavailable, "server busy")
			return
		}
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "identifier not found")
			return
		}
		if errors.Is(err, storage.ErrForbidden) {
			writeError(w, http.StatusForbidden, "identifier forbidden")
			return
		}
		if errors.Is(err, pipeline.ErrBadRequest) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, pipeline.ErrUnsupportedSource) {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported source image")
			return
		}
		h.logger.Error("pipeline transform", "identifier", redact.Identifier(req.Identifier), "identifier_hash", redact.Hash(req.Identifier), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to transform image")
		return
	}
	if result.ContentType != "" {
		contentType = result.ContentType
		w.Header().Set("Content-Type", contentType)
	}
	size, err := tmp.Seek(0, io.SeekEnd)
	if err != nil {
		h.logger.Error("stat derivative temp file", "identifier", redact.Identifier(req.Identifier), "identifier_hash", redact.Hash(req.Identifier), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to prepare response")
		return
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		h.logger.Error("rewind derivative temp file", "identifier", redact.Identifier(req.Identifier), "identifier_hash", redact.Hash(req.Identifier), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to prepare response")
		return
	}
	if cacheable {
		if err := h.derivativeCache.Put(r.Context(), key, contentType, tmp); err != nil {
			h.logger.Warn("derivative cache put", "cache_key_hash", redact.Hash(key), slog.Any("err", err))
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			h.logger.Error("rewind cached derivative temp file", "identifier", redact.Identifier(req.Identifier), "identifier_hash", redact.Hash(req.Identifier), "err", err)
			writeError(w, http.StatusInternalServerError, "failed to prepare response")
			return
		}
	}
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, tmp); err != nil {
		h.logger.Warn("write derivative", "identifier", redact.Identifier(req.Identifier), "identifier_hash", redact.Hash(req.Identifier), "err", err)
	}
}

func (h *Handler) readSourceInfo(ctx context.Context, identifier string) (sourceInfo, error) {
	rc, meta, err := h.src.Open(ctx, identifier)
	if err != nil {
		return sourceInfo{}, err
	}
	defer rc.Close()
	if h.maxSourceBytes > 0 && meta.Size > h.maxSourceBytes {
		return sourceInfo{}, fmt.Errorf("source exceeds max_source_bytes %d", h.maxSourceBytes)
	}
	// The size alone can't tell a replaced image or another caller's variant apart.
	cacheableMeta := meta.Version != "" || !meta.ModTime.IsZero()
	if h.infoCacheEnabled && cacheableMeta {
		h.infoCacheMu.RLock()
		entry, ok := h.infoCache[identifier]
		h.infoCacheMu.RUnlock()
		if ok && entry.size == meta.Size && entry.modTime.Equal(meta.ModTime) && entry.version == meta.Version {
			return entry.sourceInfo, nil
		}
	}
	path := ""
	if f, ok := rc.(interface{ Name() string }); ok {
		path = f.Name()
	}
	if path == "" {
		tmp, err := os.CreateTemp("", "triplet-info-source-*")
		if err != nil {
			return sourceInfo{}, fmt.Errorf("source temp file: %w", err)
		}
		path = tmp.Name()
		defer os.Remove(path)
		var reader io.Reader = rc
		if h.maxSourceBytes > 0 {
			reader = io.LimitReader(rc, h.maxSourceBytes+1)
		}
		n, err := io.Copy(tmp, reader)
		if err != nil {
			_ = tmp.Close()
			return sourceInfo{}, fmt.Errorf("spool image: %w", err)
		}
		if h.maxSourceBytes > 0 && n > h.maxSourceBytes {
			_ = tmp.Close()
			return sourceInfo{}, fmt.Errorf("source exceeds max_source_bytes %d", h.maxSourceBytes)
		}
		if err := tmp.Close(); err != nil {
			return sourceInfo{}, fmt.Errorf("close source temp file: %w", err)
		}
	}
	release, err := h.vipsLimiter.Acquire(ctx)
	if err != nil {
		return sourceInfo{}, fmt.Errorf("%w: acquire vips worker: %w", pipeline.ErrBusy, err)
	}
	defer release()

	params := gv.NewImportParams()
	params.Access.Set(gv.AccessSequential)
	img, err := gv.LoadImageFromFileDirect(path, params)
	if err != nil {
		err = pipeline.WrapSourceLoadError("load", err)
		return sourceInfo{}, fmt.Errorf("vips load %q size=%d content_type=%q mod_time=%s: %w", path, meta.Size, meta.ContentType, meta.ModTime.Format(time.RFC3339Nano), err)
	}
	defer img.Close()
	width, height := pipeline.DisplaySize(img, path)
	info := sourceInfo{width: width, height: height}
	if err := pipeline.CheckSourcePixels(info.width, info.height, h.maxSourcePixels); err != nil {
		return sourceInfo{}, err
	}
	if h.infoMetadata.PhysicalDimensions {
		info.mmPerPixel = mmPerPixel(img, path)
	}
	if h.infoMetadata.RightsFromWebStatement {
		info.rights = webStatementRights(pipeline.BlobPrefix(img, "xmp-data", maxXMPBytes))
	}
	if h.infoCacheEnabled && cacheableMeta {
		h.infoCacheMu.Lock()
		if len(h.infoCache) >= maxInfoCacheEntries {
			for key := range h.infoCache {
				delete(h.infoCache, key)
				break
			}
		}
		h.infoCache[identifier] = cachedDimensions{
			sourceInfo: info,
			size:       meta.Size,
			modTime:    meta.ModTime,
			version:    meta.Version,
		}
		h.infoCacheMu.Unlock()
	}
	return info, nil
}

func (h *Handler) sourceMeta(ctx context.Context, identifier string) (storage.Meta, error) {
	if metaReader, ok := h.src.(storage.MetaReader); ok {
		meta, err := metaReader.Meta(ctx, identifier)
		if err != nil {
			return storage.Meta{}, err
		}
		if h.maxSourceBytes > 0 && meta.Size > h.maxSourceBytes {
			return storage.Meta{}, fmt.Errorf("source exceeds max_source_bytes %d", h.maxSourceBytes)
		}
		return meta, nil
	}
	rc, meta, err := h.src.Open(ctx, identifier)
	if err != nil {
		return storage.Meta{}, err
	}
	defer rc.Close()
	if h.maxSourceBytes > 0 && meta.Size > h.maxSourceBytes {
		return storage.Meta{}, fmt.Errorf("source exceeds max_source_bytes %d", h.maxSourceBytes)
	}
	return meta, nil
}

func (h *Handler) maybeServeCacheInvalidation(w http.ResponseWriter, r *http.Request) bool {
	identifier, ok, err := h.cacheInvalidationIdentifier(r.URL.EscapedPath())
	if !ok {
		return false
	}
	h.cors.SetHeaders(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return true
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return true
	}
	if h.invalidationToken == "" {
		writeError(w, http.StatusNotFound, "not found")
		return true
	}
	if !h.authorizedInvalidation(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="triplet-image-cache"`)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return true
	}
	if !h.clientAllowedToInvalidate(r) {
		writeError(w, http.StatusForbidden, "forbidden")
		return true
	}
	version := time.Now().UTC().Format(time.RFC3339Nano)
	if err := h.derivativeCache.Put(r.Context(), invalidationMarkerKey(identifier), "text/plain; charset=utf-8", strings.NewReader(version)); err != nil {
		h.logger.Error("derivative cache invalidate", "identifier", redact.Identifier(identifier), "identifier_hash", redact.Hash(identifier), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to invalidate cache")
		return true
	}
	h.infoCacheMu.Lock()
	delete(h.infoCache, identifier)
	h.infoCacheMu.Unlock()
	if invalidator, ok := h.src.(storage.AuthInvalidator); ok {
		if err := invalidator.InvalidateAuth(r.Context(), identifier); err != nil {
			h.logger.Warn("source auth cache invalidate", "identifier", redact.Identifier(identifier), "identifier_hash", redact.Hash(identifier), "err", err)
		}
	}
	h.logger.Info("derivative cache invalidated", "identifier", redact.Identifier(identifier), "identifier_hash", redact.Hash(identifier))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNoContent)
	return true
}

func (h *Handler) cacheInvalidationIdentifier(path string) (string, bool, error) {
	rest := strings.TrimPrefix(path, h.prefix)
	if rest == path {
		return "", false, nil
	}
	const suffix = "/cache/invalidate"
	if !strings.HasSuffix(rest, suffix) {
		return "", false, nil
	}
	raw := strings.TrimSuffix(rest, suffix)
	raw = strings.TrimPrefix(raw, "/")
	if raw == "" {
		return "", true, fmt.Errorf("empty identifier")
	}
	identifier, err := url.PathUnescape(raw)
	if err != nil {
		return "", true, fmt.Errorf("identifier: %v", err)
	}
	if strings.ContainsAny(identifier, "\x00\n\r") {
		return "", true, fmt.Errorf("identifier contains illegal control character")
	}
	return identifier, true, nil
}

func (h *Handler) authorizedInvalidation(r *http.Request) bool {
	token := bearerToken(r)
	if token == "" || h.invalidationToken == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(h.invalidationToken)) == 1
}

func (h *Handler) clientAllowedToInvalidate(r *http.Request) bool {
	if len(h.invalidationCIDRs) == 0 {
		return true
	}
	ip := requestClientIP(r, h.trustedProxies)
	if ip == nil {
		return false
	}
	for _, cidr := range h.invalidationCIDRs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[len("Bearer "):])
}

func requestClientIP(r *http.Request, trustedProxies []*net.IPNet) net.IP {
	remote := remoteIP(r.RemoteAddr)
	if ipInCIDRs(remote, trustedProxies) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			ip, _, _ := strings.Cut(xff, ",")
			if parsed := net.ParseIP(strings.TrimSpace(ip)); parsed != nil {
				return parsed
			}
		}
		if parsed := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); parsed != nil {
			return parsed
		}
	}
	return remote
}

func remoteIP(remoteAddr string) net.IP {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	return net.ParseIP(strings.TrimSpace(host))
}

func ipInCIDRs(ip net.IP, cidrs []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, cidr := range cidrs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func (h *Handler) derivativeInvalidationVersion(ctx context.Context, identifier string) string {
	rc, entry, err := h.derivativeCache.Get(ctx, invalidationMarkerKey(identifier))
	if err != nil {
		if !errors.Is(err, cache.ErrMiss) {
			h.logger.Warn("derivative cache invalidation marker get", "identifier", redact.Identifier(identifier), "identifier_hash", redact.Hash(identifier), slog.Any("err", err))
		}
		return ""
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 256))
	if err == nil {
		if version := strings.TrimSpace(string(b)); version != "" {
			return version
		}
	}
	if !entry.StoredAt.IsZero() {
		return entry.StoredAt.UTC().Format(time.RFC3339Nano)
	}
	return ""
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (h *Handler) canonicalImageURL(req parse.Request) string {
	return h.publicBaseURL + h.prefix + "/" + escapeIdentifierPathSegment(req.Identifier) + "/" +
		regionString(req.Region) + "/" +
		sizeString(req.Size) + "/" +
		rotationString(req.Rotation) + "/" +
		string(req.Quality) + "." + string(req.Format)
}

func escapeIdentifierPathSegment(identifier string) string {
	return strings.ReplaceAll(url.PathEscape(identifier), ":", "%3A")
}

func regionString(r parse.Region) string {
	switch r.Kind {
	case parse.RegionFull:
		return "full"
	case parse.RegionSquare:
		return "square"
	case parse.RegionPercent:
		return "pct:" + formatFloat(r.X) + "," + formatFloat(r.Y) + "," + formatFloat(r.W) + "," + formatFloat(r.H)
	default:
		return formatFloat(r.X) + "," + formatFloat(r.Y) + "," + formatFloat(r.W) + "," + formatFloat(r.H)
	}
}

func sizeString(s parse.Size) string {
	prefix := ""
	if s.Upscale {
		prefix = "^"
	}
	switch s.Kind {
	case parse.SizeMax, parse.SizeMaxUp:
		return prefix + "max"
	case parse.SizeWidth:
		return prefix + strconv.Itoa(s.W) + ","
	case parse.SizeHeight:
		return prefix + "," + strconv.Itoa(s.H)
	case parse.SizeWH:
		return prefix + strconv.Itoa(s.W) + "," + strconv.Itoa(s.H)
	case parse.SizeBestFit:
		return prefix + "!" + strconv.Itoa(s.W) + "," + strconv.Itoa(s.H)
	case parse.SizePercent:
		return prefix + "pct:" + formatFloat(s.Percent)
	default:
		return ""
	}
}

func rotationString(r parse.Rotation) string {
	out := ""
	if r.Mirror {
		out = "!"
	}
	return out + formatFloat(r.Degrees)
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func derivativeETag(key string) string {
	sum := sha256.Sum256([]byte(key))
	return `"` + fmt.Sprintf("%x", sum[:]) + `"`
}

func derivativeKey(req parse.Request, meta storage.Meta) (string, bool) {
	key := cache.DerivativeKey(req)
	version := strings.TrimSpace(meta.Version)
	if version == "" && (meta.Size > 0 || !meta.ModTime.IsZero()) {
		version = fmt.Sprintf("meta:%d:%d", meta.Size, meta.ModTime.UnixNano())
	}
	if version == "" {
		return key, false
	}
	return key + "#source=" + version, true
}

func invalidationMarkerKey(identifier string) string {
	return "iiif/3/" + identifier + "/cache/invalidation"
}

func ifNoneMatchMatches(values []string, etag string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			candidate := strings.TrimSpace(part)
			if candidate == "*" || candidate == etag {
				return true
			}
		}
	}
	return false
}

func contentTypeForFormat(format parse.Format) string {
	switch format {
	case parse.FormatJPG:
		return "image/jpeg"
	case parse.FormatPNG:
		return "image/png"
	case parse.FormatGIF:
		return "image/gif"
	case parse.FormatWEBP:
		return "image/webp"
	case parse.FormatTIF:
		return "image/tiff"
	case parse.FormatJP2:
		return "image/jp2"
	case parse.FormatPDF:
		return "application/pdf"
	default:
		return "application/octet-stream"
	}
}
