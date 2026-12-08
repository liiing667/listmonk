package main

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/disintegration/imaging"
	"github.com/knadh/listmonk/internal/media"
	"github.com/knadh/listmonk/models"
	"github.com/labstack/echo/v5"
)

const (
	thumbPrefix   = "thumb_"
	thumbnailSize = 250

	// Max number of pixels below which a thumbnail is generated (to prevent memory exhaustion). 16megapixels.
	maxThumbnailPixels = 16 * 1000 * 1000
)

var (
	vectorExts = []string{"svg"}
	imageExts  = []string{"gif", "png", "jpg", "jpeg"}
)

// mediaQueryDefaults is the allow list of filter query params.
var mediaQueryDefaults = map[string]string{
	"page":     "",
	"per_page": "100",
	"query":    "",
	"tag":      "",
}

// mediaView is the admin view for the media gallery page.
type mediaView struct {
	adminView

	Tags     []media.Tag
	Media    []media.Media
	Provider string
	Page     models.PageProps
}

// ViewMedia renders the HTML gallery view for uploaded media.
func (a *App) ViewMedia(c *echo.Context) error {
	res, props, err := a.getMedia(c)
	if err != nil {
		return err
	}

	tags, err := a.core.GetMediaTags(a.cfg.MediaUpload.Provider)
	if err != nil {
		return err
	}

	data := mediaView{
		Tags:      tags,
		adminView: newAdminView(c, a.i18n.T("globals.terms.media"), "", "campaigns.media"),
		Media:     res,
		Provider:  a.cfg.MediaUpload.Provider,
		Page:      props,
	}

	return renderPaginated(c, "admin-media", data, data.Page, len(res))
}

// ViewMediaFragment renders the header/footer-less media gallery for in iframes (popup dialogs).
func (a *App) ViewMediaFragment(c *echo.Context) error {
	res, props, err := a.getMedia(c)
	if err != nil {
		return err
	}

	tags, err := a.core.GetMediaTags(a.cfg.MediaUpload.Provider)
	if err != nil {
		return err
	}

	data := mediaView{
		Tags:      tags,
		adminView: newAdminView(c, a.i18n.T("globals.terms.media"), "", "campaigns.media"),
		Media:     res,
		Provider:  a.cfg.MediaUpload.Provider,
		Page:      props,
	}

	return renderPaginated(c, "admin-media-fragment", data, data.Page, len(res))
}

// getMedia queries paginated media items from the DB.
func (a *App) getMedia(c *echo.Context) ([]media.Media, models.PageProps, error) {
	q := makeQuery(c.Request().URL.Query(), mediaQueryDefaults)

	pg := a.pg.NewFromURL(q)
	res, total, err := a.core.QueryMedia(a.cfg.MediaUpload.Provider, a.media, q.Get("query"), q["tag"], pg.Offset, pg.Limit)
	if err != nil {
		return nil, models.PageProps{}, err
	}

	return res, models.NewPageProps(q, total, pg.Page, pg.PerPage), nil
}

// UploadMedia handles media file uploads.
func (a *App) UploadMedia(c *echo.Context) error {
	file, err := c.FormFile("file")
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest,
			a.i18n.Ts("globals.messages.invalidFile", "error", err.Error()))
	}

	if file.Size == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, a.i18n.T("globals.messages.invalidData"))
	}

	if file.Size > a.cfg.MediaUpload.MaxFileSize*1024 {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge,
			a.i18n.Ts("media.fileTooLarge", "size", strconv.FormatInt(a.cfg.MediaUpload.MaxFileSize, 10)))
	}

	// Read the file from the HTTP form.
	src, err := file.Open()
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError,
			a.i18n.Ts("globals.messages.errorReadingFile", "error", err.Error()))
	}
	defer src.Close()

	var (
		// Naive check for content type and extension.
		ext         = strings.TrimPrefix(strings.ToLower(filepath.Ext(file.Filename)), ".")
		contentType = file.Header.Get("Content-Type")
	)

	// Validate file extension.
	if !inArray("*", a.cfg.MediaUpload.Extensions) {
		if ok := inArray(ext, a.cfg.MediaUpload.Extensions); !ok {
			return echo.NewHTTPError(http.StatusBadRequest,
				a.i18n.Ts("globals.messages.unsupportedFileType", "type", ext))
		}
	}

	// Sanitize the filename.
	fName := makeFilename(file.Filename)

	// If the filename already exists in the DB, make it unique by adding a random suffix.
	if _, err := a.core.GetMedia(0, "", fName, a.media); err == nil {
		suffix, err := generateRandomString(6)
		if err != nil {
			a.log.Printf("error generating random string: %v", err)
			return echo.NewHTTPError(http.StatusInternalServerError, a.i18n.T("globals.messages.internalError"))
		}

		fName = appendSuffixToFilename(fName, suffix)
	}

	// Upload the file to the media store.
	fName, err = a.putMediaObject(fName, contentType, src)
	if err != nil {
		a.log.Printf("error uploading file: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError,
			a.i18n.Ts("globals.messages.errorUploadingFile", "error", err.Error()))
	}

	// This keeps track of whether the file has to be deleted from the DB and the store
	// if any of the subsequent steps fail.
	var (
		cleanUp    = false
		thumbfName = ""
	)
	defer func() {
		if cleanUp {
			a.media.Delete(fName)

			if thumbfName != "" {
				a.media.Delete(thumbfName)
			}
		}
	}()

	// Thumbnail width and height.
	var width, height int

	// Create thumbnail from file for non-vector formats.
	isImage := inArray(ext, imageExts)
	if isImage {
		thumbFile, wi, he, err := processImage(file)
		if err != nil {
			cleanUp = true
			a.log.Printf("error resizing image: %v", err)
			return echo.NewHTTPError(http.StatusInternalServerError,
				a.i18n.Ts("media.errorResizing", "error", err.Error()))
		}
		width = wi
		height = he

		// Large originals are retained without generating a thumbnail.
		if thumbFile != nil {
			tf, err := a.media.Put(thumbPrefix+fName, contentType, thumbFile)
			if err != nil {
				cleanUp = true
				a.log.Printf("error saving thumbnail: %v", err)
				return echo.NewHTTPError(http.StatusInternalServerError,
					a.i18n.Ts("media.errorSavingThumbnail", "error", err.Error()))
			}
			thumbfName = tf
		}
	}
	if inArray(ext, vectorExts) {
		thumbfName = fName
	}

	// Images have metadata.
	meta := models.JSON{}
	if isImage {
		meta = models.JSON{
			"width":  width,
			"height": height,
		}
	}

	// Insert the media into the DB.
	m, err := a.core.InsertMedia(fName, thumbfName, contentType, meta, c.Request().MultipartForm.Value["tags"], a.cfg.MediaUpload.Provider, a.media)
	if err != nil {
		cleanUp = true
		return err
	}

	return c.JSON(http.StatusOK, okResp{m})
}

// GetAllMedia handles retrieval of uploaded media.
func (a *App) GetAllMedia(c *echo.Context) error {
	var (
		query = c.FormValue("query")

		pg = a.pg.NewFromURL(c.Request().URL.Query())
	)
	// Fetch the media items from the DB.
	res, total, err := a.core.QueryMedia(a.cfg.MediaUpload.Provider, a.media, query, c.Request().URL.Query()["tag"], pg.Offset, pg.Limit)
	if err != nil {
		return err
	}

	out := models.PageResults{
		Results: res,
		PageProps: models.PageProps{
			Total:   total,
			Page:    pg.Page,
			PerPage: pg.PerPage,
		},
	}

	return c.JSON(http.StatusOK, okResp{out})
}

// GetMedia handles retrieval of a media item by ID.
func (a *App) GetMedia(c *echo.Context) error {
	// Fetch the media item from the DB.
	id := getID(c)
	out, err := a.core.GetMedia(id, "", "", a.media)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, okResp{out})
}

// GetMediaTags returns media tags and their counts.
func (a *App) GetMediaTags(c *echo.Context) error {
	out, err := a.core.GetMediaTags(a.cfg.MediaUpload.Provider)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, okResp{out})
}

// UpdateMedia updates a media item's tags.
func (a *App) UpdateMedia(c *echo.Context) error {
	var m struct {
		Tags []string `json:"tags"`
	}

	if err := c.Bind(&m); err != nil {
		return err
	}

	out, err := a.core.UpdateMedia(getID(c), m.Tags, a.media)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, okResp{out})
}

// DeleteMedia handles deletion of uploaded media.
func (a *App) DeleteMedia(c *echo.Context) error {

	id := getID(c)
	lock := a.mediaDeleteLock(id)
	lock.Lock()
	defer lock.Unlock()

	// Fetch the record first. The database row is removed only after every
	// storage object has been reclaimed. This keeps the same DELETE endpoint
	// usable as a retry after a transient storage/occupation failure.
	m, err := a.core.GetMedia(id, "", "", a.media)
	if err != nil {
		return err
	}

	if err := a.reclaimMediaFiles(m); err != nil {
		a.recordMediaDeletionFailure(m, err)
		a.log.Printf("error deleting media %d (%s): %v", id, m.Filename, err)
		return echo.NewHTTPError(http.StatusConflict, fmt.Sprintf(
			"media %d (%s) could not be fully deleted: %v. A retryable deletion record was preserved; retry DELETE /api/media/%d after the occupied storage object is released.",
			id, m.Filename, err, id))
	}

	// The storage objects are gone. Remove the DB row (and its retry record
	// via the foreign-key cascade if one exists).
	if _, err := a.core.DeleteMedia(id); err != nil {
		a.log.Printf("error deleting media DB record %d after storage cleanup: %v", id, err)
		return echo.NewHTTPError(http.StatusInternalServerError,
			a.i18n.Ts("globals.messages.errorDeleting", "name", "{globals.terms.media}", "error", err.Error()))
	}

	return c.JSON(http.StatusOK, okResp{true})
}

func (a *App) mediaDeleteLock(id int) *sync.Mutex {
	value, _ := a.mediaDeleteLocks.LoadOrStore(id, &sync.Mutex{})
	return value.(*sync.Mutex)
}

// putMediaObject stores an upload and retries with a fresh name when the
// filesystem provider reports an exclusive-create collision. The initial DB
// check handles sequential duplicates; this closes the concurrent race where
// two requests resolve and upload the same sanitized name at the same time.
func (a *App) putMediaObject(name, contentType string, src io.ReadSeeker) (string, error) {
	candidate := name
	for attempt := 0; attempt < 10; attempt++ {
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return "", err
		}

		storedName, err := a.media.Put(candidate, contentType, src)
		if err == nil {
			return storedName, nil
		}
		if !errors.Is(err, media.ErrObjectExists) {
			return "", err
		}

		suffix, err := generateRandomString(8)
		if err != nil {
			return "", err
		}
		candidate = appendSuffixToFilename(name, suffix)
	}

	return "", fmt.Errorf("could not allocate a unique storage filename for %q", name)
}

// reclaimMediaFiles deletes the original and all known thumbnail names.
// Missing objects are treated as already reclaimed by the store providers.
func (a *App) reclaimMediaFiles(m media.Media) error {
	var errs []error

	deleteObject := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if err := a.media.Delete(name); err != nil {
			errs = append(errs, fmt.Errorf("delete %q: %w", name, err))
		}
	}

	deleteObject(m.Filename)
	if m.Thumb != "" && m.Thumb != m.Filename {
		deleteObject(m.Thumb)
	}

	// Current and historical records may use the conventional thumbnail name
	// even when the thumb column is empty or stores the vector original.
	conventionalThumb := thumbPrefix + m.Filename
	if m.Thumb != conventionalThumb {
		deleteObject(conventionalThumb)
	}

	return errors.Join(errs...)
}

// recordMediaDeletionFailure persists a retryable reclaim attempt. The media
// row remains in place, so the next DELETE /api/media/:id retries the same
// objects without losing identity or affecting other media items.
func (a *App) recordMediaDeletionFailure(m media.Media, deleteErr error) {
	if a.db == nil {
		return
	}

	_, err := a.db.Exec(`
		INSERT INTO media_deletion_jobs
			(media_id, provider, filename, thumb_filename, status, attempts, last_error, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'pending', 1, $5, NOW(), NOW())
		ON CONFLICT (media_id) DO UPDATE SET
			provider = EXCLUDED.provider,
			filename = EXCLUDED.filename,
			thumb_filename = EXCLUDED.thumb_filename,
			status = 'pending',
			attempts = media_deletion_jobs.attempts + 1,
			last_error = EXCLUDED.last_error,
			updated_at = NOW()
	`, m.ID, m.Provider, m.Filename, m.Thumb, deleteErr.Error())
	if err != nil {
		a.log.Printf("error recording media deletion retry for %d: %v", m.ID, err)
	}
}

// ServeS3Media serves media files stored in S3 when the public URL is a relative path.
func (a *App) ServeS3Media(c *echo.Context) error {
	key := c.Param("filepath")
	if key == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "missing media file path")
	}

	b, err := a.media.GetBlob(key)
	if err != nil {
		a.log.Printf("error fetching media from s3 %s: %v", key, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "error fetching media")
	}

	// Detect content type from file bites.
	ctype := http.DetectContentType(b)
	switch ctype {
	// Images like SVGs will be detected as text/plain, so for those types, fall back
	// to using the simple file extension check.
	case "text/plain; charset=utf-8", "text/xml; charset=utf-8", "application/octet-stream":
		if typ := mime.TypeByExtension(filepath.Ext(key)); typ != "" {
			ctype = typ
		}
	}

	return c.Stream(http.StatusOK, ctype, bytes.NewReader(b))
}

// processImage reads the image file and returns thumbnail bytes and
// the original image's width, and height. Images above maxThumbnailPixels
// don't generate thumbnails to prevent potential memory exhaustion.
func processImage(file *multipart.FileHeader) (*bytes.Reader, int, int, error) {
	src, err := file.Open()
	if err != nil {
		return nil, 0, 0, err
	}
	defer src.Close()

	cfg, _, err := image.DecodeConfig(src)
	if err != nil {
		return nil, 0, 0, err
	}

	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, 0, 0, errors.New("invalid image dimensions")
	}

	// Skip thumbnail generation for lage images.
	if cfg.Width > maxThumbnailPixels/cfg.Height {
		return nil, cfg.Width, cfg.Height, nil
	}
	if _, err := src.Seek(0, 0); err != nil {
		return nil, 0, 0, err
	}

	img, err := imaging.Decode(src)
	if err != nil {
		return nil, 0, 0, err
	}

	// Encode the image into a byte slice as PNG.
	var (
		thumb = imaging.Fit(img, thumbnailSize, thumbnailSize, imaging.Lanczos)
		out   bytes.Buffer
	)
	if err := imaging.Encode(&out, thumb, imaging.PNG); err != nil {
		return nil, 0, 0, err
	}

	b := img.Bounds().Max
	return bytes.NewReader(out.Bytes()), b.X, b.Y, nil
}
