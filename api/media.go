package api

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/utils"

	"github.com/gorilla/mux"
)

func getMediaUploadDir() string {
	dir := strings.TrimSpace(os.Getenv("MEDIA_UPLOAD_DIR"))
	if dir == "" {
		dir = "uploads"
	}
	return dir
}

func getMaxUploadBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("MAX_UPLOAD_MB"))
	mb := int64(25)
	if raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			mb = parsed
		}
	}
	return mb * 1024 * 1024
}

func generateMediaUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func classifyAndValidateMedia(filename, headerMime string, head []byte) (mediaKind string, canonicalMime string, ok bool) {
	ext := strings.ToLower(filepath.Ext(filename))
	detected := strings.ToLower(strings.Split(http.DetectContentType(head), ";")[0])
	hdr := strings.ToLower(strings.Split(strings.TrimSpace(headerMime), ";")[0])
	lowerHead := strings.ToLower(string(head))

	// Check SVG explicitly first (DetectContentType often sees text/xml or text/plain)
	if ext == ".svg" {
		if strings.Contains(lowerHead, "<svg") && !strings.Contains(lowerHead, "<script") {
			return "svg", "image/svg+xml", true
		}
		return "", "", false
	}

	switch ext {
	case ".png":
		if detected == "image/png" {
			return "image", "image/png", true
		}
	case ".jpg", ".jpeg":
		if detected == "image/jpeg" {
			return "image", "image/jpeg", true
		}
	case ".gif":
		if detected == "image/gif" {
			return "image", "image/gif", true
		}
	case ".webp":
		if detected == "image/webp" || (len(head) >= 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WEBP") {
			return "image", "image/webp", true
		}
	case ".pdf":
		if detected == "application/pdf" || (len(head) >= 4 && string(head[0:4]) == "%PDF") {
			return "pdf", "application/pdf", true
		}
	case ".mp4":
		if detected == "video/mp4" || hdr == "video/mp4" || strings.Contains(string(head), "ftyp") {
			return "video", "video/mp4", true
		}
	case ".webm":
		if strings.HasPrefix(hdr, "audio/") {
			return "audio", "audio/webm", true
		}
		if detected == "video/webm" || detected == "application/octet-stream" || hdr == "video/webm" {
			return "video", "video/webm", true
		}
	case ".ogv":
		if detected == "application/ogg" || hdr == "video/ogg" {
			return "video", "video/ogg", true
		}
	case ".mp3":
		if detected == "audio/mpeg" || detected == "application/octet-stream" || hdr == "audio/mpeg" || hdr == "audio/mp3" ||
			(len(head) >= 3 && string(head[0:3]) == "ID3") {
			return "audio", "audio/mpeg", true
		}
	case ".wav":
		if detected == "audio/wave" || detected == "audio/wav" || (len(head) >= 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WAVE") {
			return "audio", "audio/wav", true
		}
	case ".ogg", ".oga":
		if detected == "application/ogg" || detected == "audio/ogg" || hdr == "audio/ogg" {
			return "audio", "audio/ogg", true
		}
	case ".m4a":
		if strings.Contains(string(head), "ftyp") || hdr == "audio/mp4" || hdr == "audio/x-m4a" {
			return "audio", "audio/mp4", true
		}
	}

	return "", "", false
}

func UploadMediaHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}
	if user.UserType != "teacher" && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: only teachers and admins can upload media")
		return
	}

	maxBytes := getMaxUploadBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+1024*1024)
	if err := r.ParseMultipartForm(maxBytes); err != nil {
		utils.WriteError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("Upload exceeds maximum size (%d MB) or invalid multipart form", maxBytes/(1024*1024)))
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Multipart field 'file' is required")
		return
	}
	defer file.Close()

	if header.Size > maxBytes {
		utils.WriteError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("File exceeds maximum allowed size (%d MB)", maxBytes/(1024*1024)))
		return
	}

	headBuf := make([]byte, 512)
	n, readErr := io.ReadFull(file, headBuf)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		utils.WriteError(w, http.StatusBadRequest, "Failed to inspect uploaded file")
		return
	}
	head := headBuf[:n]
	if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to read uploaded stream")
		return
	}

	mediaKind, canonicalMime, ok := classifyAndValidateMedia(header.Filename, header.Header.Get("Content-Type"), head)
	if !ok {
		utils.WriteError(w, http.StatusBadRequest, "Unsupported or invalid file type. Allowed: png, jpg, gif, webp, svg, mp4, webm, ogv, mp3, wav, ogg, m4a, pdf")
		return
	}

	uploadDir := getMediaUploadDir()
	if err := os.MkdirAll(uploadDir, 0755); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to create upload directory")
		return
	}

	uuidStr, err := generateMediaUUID()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to allocate asset identifier")
		return
	}

	ext := strings.ToLower(filepath.Ext(header.Filename))
	diskFilename := uuidStr + ext
	storedPath := filepath.Join(uploadDir, diskFilename)

	dst, err := os.OpenFile(storedPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to write uploaded file")
		return
	}

	written, copyErr := io.Copy(dst, io.LimitReader(file, maxBytes+1))
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil || written > maxBytes {
		_ = os.Remove(storedPath)
		if written > maxBytes {
			utils.WriteError(w, http.StatusRequestEntityTooLarge, "File exceeds maximum allowed upload limit")
			return
		}
		utils.WriteError(w, http.StatusInternalServerError, "Failed to save uploaded file")
		return
	}

	asset := models.MediaAsset{
		UUID:         uuidStr,
		OwnerID:      user.ID,
		OriginalName: filepath.Base(header.Filename),
		StoredPath:   storedPath,
		MimeType:     canonicalMime,
		MediaKind:    mediaKind,
		SizeBytes:    written,
		URL:          "/media/" + uuidStr,
	}

	if err := db.DB.Create(&asset).Error; err != nil {
		_ = os.Remove(storedPath)
		utils.WriteError(w, http.StatusInternalServerError, "Failed to save media metadata")
		return
	}

	utils.RecordAudit(user, "media.upload", "media_asset", asset.ID, map[string]any{
		"uuid":          asset.UUID,
		"media_kind":    asset.MediaKind,
		"mime_type":     asset.MimeType,
		"size_bytes":    asset.SizeBytes,
		"original_name": asset.OriginalName,
	})

	utils.WriteJSON(w, http.StatusCreated, asset)
}

func ServeMediaHandler(w http.ResponseWriter, r *http.Request) {
	uuidStr := strings.TrimSpace(mux.Vars(r)["uuid"])
	if uuidStr == "" {
		utils.WriteError(w, http.StatusBadRequest, "Missing media identifier")
		return
	}

	var asset models.MediaAsset
	if err := db.DB.Where("uuid = ?", uuidStr).First(&asset).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Media asset not found")
		return
	}

	f, err := os.Open(asset.StoredPath)
	if err != nil {
		utils.WriteError(w, http.StatusNotFound, "Media file missing on storage")
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Unable to stat media file")
		return
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("Content-Type", asset.MimeType)
	if asset.MediaKind == "svg" {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	}

	http.ServeContent(w, r, asset.OriginalName, info.ModTime(), f)
}

func ListMediaHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}
	if user.UserType != "teacher" && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	query := db.DB.Model(&models.MediaAsset{}).Order("created_at DESC")
	if user.UserType != "admin" {
		query = query.Where("owner_id = ?", user.ID)
	}

	var assets []models.MediaAsset
	if err := query.Find(&assets).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to list media assets")
		return
	}

	utils.WriteJSON(w, http.StatusOK, assets)
}

func DeleteMediaHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	uuidStr := strings.TrimSpace(mux.Vars(r)["uuid"])
	var asset models.MediaAsset
	if err := db.DB.Where("uuid = ?", uuidStr).First(&asset).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Media asset not found")
		return
	}

	if user.UserType != "admin" && asset.OwnerID != user.ID {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you do not own this media asset")
		return
	}

	if err := db.DB.Unscoped().Delete(&asset).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to delete media metadata")
		return
	}

	if asset.StoredPath != "" {
		_ = os.Remove(asset.StoredPath)
	}

	utils.RecordAudit(user, "media.delete", "media_asset", asset.ID, map[string]any{
		"uuid":          asset.UUID,
		"original_name": asset.OriginalName,
	})

	utils.WriteJSON(w, http.StatusOK, map[string]string{
		"message": "Media asset deleted",
		"uuid":    asset.UUID,
	})
}
