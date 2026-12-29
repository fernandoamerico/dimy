package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/fernandoamerico/dimy/db"
	"github.com/google/uuid"
)

// UploadResponse is returned to the client after a successful upload
type UploadResponse struct {
	URL string `json:"url"`
}

// uploadTypes maps the accepted extensions to the Content-Type we store and
// serve. The client's Content-Type is ignored, and HTML or scripts never pass.
var uploadTypes = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif",
	".webp": "image/webp", ".jfif": "image/jpeg", ".bmp": "image/bmp", ".avif": "image/avif", ".svg": "image/svg+xml", ".ico": "image/x-icon",
	".pdf": "application/pdf", ".mp4": "video/mp4", ".webm": "video/webm", ".mp3": "audio/mpeg",
	".doc":  "application/msword",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xls":  "application/vnd.ms-excel",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".ppt":  "application/vnd.ms-powerpoint",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// maxUploadBytes is UPLOAD_MAX_MB, 25 MB by default.
func maxUploadBytes() int64 {
	if mb, err := strconv.ParseInt(os.Getenv("UPLOAD_MAX_MB"), 10, 64); err == nil && mb > 0 {
		return mb << 20
	}
	return 25 << 20
}

// UploadDir is where local uploads live. Mount a volume here to keep them.
func UploadDir() string {
	if dir := os.Getenv("UPLOAD_DIR"); dir != "" {
		return dir
	}
	return "./frontend/public/uploads"
}

// UploadHandler handles file uploads and routes them to local storage, R2 or Supabase
func UploadHandler(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes())
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "Arquivo grande demais", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Unable to parse form", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "File is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(header.Filename))
	mimeType, allowed := uploadTypes[ext]
	if !allowed {
		http.Error(w, "Tipo de arquivo não permitido", http.StatusUnsupportedMediaType)
		return
	}
	filename := fmt.Sprintf("%d_%s", time.Now().UnixNano(), unsafeChars.ReplaceAllString(header.Filename, "_"))

	var dimensions string
	if strings.HasPrefix(mimeType, "image/") {
		if cfg, _, err := image.DecodeConfig(file); err == nil {
			dimensions = fmt.Sprintf("%dx%d", cfg.Width, cfg.Height)
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			http.Error(w, "Unable to read file", http.StatusInternalServerError)
			return
		}
	}

	var r2Enabled bool
	db.Instance.QueryRow("SELECT enabled FROM extensions WHERE id = 'cloudflare_r2'").Scan(&r2Enabled)

	var supabaseEnabled bool
	db.Instance.QueryRow("SELECT enabled FROM extensions WHERE id = 'supabase_storage'").Scan(&supabaseEnabled)

	var fileURL string
	var errUpload error

	switch {
	case r2Enabled:
		fileURL, errUpload = uploadToR2(r.Context(), file, filename, mimeType)
	case supabaseEnabled:
		fileURL, errUpload = uploadToSupabase(file, filename, mimeType)
	default:
		fileURL, errUpload = uploadToLocal(file, filename)
	}
	if errUpload != nil {
		log.Println("upload failed:", errUpload)
		http.Error(w, "Falha ao salvar o arquivo", http.StatusInternalServerError)
		return
	}

	mediaID := uuid.New().String()
	_, errDb := db.Instance.Exec(`INSERT INTO media_files 
		(id, name, filename, url, size, mime_type, dimensions, alt, comment) 
		VALUES ($1, $2, $3, $4, $5, $6, $7, '', '')`,
		mediaID, header.Filename, filename, fileURL, header.Size, mimeType, dimensions)
	if errDb != nil {
		log.Println("Warning: Failed to save media_files record:", errDb)
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(UploadResponse{URL: fileURL})
}

func uploadToLocal(file io.Reader, filename string) (string, error) {
	if err := os.MkdirAll(UploadDir(), 0755); err != nil {
		return "", err
	}

	dst, err := os.Create(filepath.Join(UploadDir(), filename))
	if err != nil {
		return "", err
	}
	defer dst.Close()

	if _, err := io.Copy(dst, file); err != nil {
		return "", err
	}

	return "/uploads/" + filename, dst.Close()
}

func uploadToR2(ctx context.Context, file io.Reader, filename string, contentType string) (string, error) {
	// Fetch credentials from database
	var accountId, accessKey, secretKey, bucketName, publicDomain string

	rows, err := db.Instance.Query(`
		SELECT key, value FROM system_configs 
		WHERE key IN ('r2_account_id', 'r2_access_key', 'r2_secret_key', 'r2_bucket', 'r2_public_domain')
	`)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		switch k {
		case "r2_account_id":
			accountId = v
		case "r2_access_key":
			accessKey = v
		case "r2_secret_key":
			secretKey = v
		case "r2_bucket":
			bucketName = v
		case "r2_public_domain":
			publicDomain = v
		}
	}

	if accountId == "" || accessKey == "" || secretKey == "" || bucketName == "" {
		return "", fmt.Errorf("R2 credentials not fully configured in settings")
	}

	if publicDomain == "" {
		// fallback to standard R2 dev domain format if possible, or just fail
		return "", fmt.Errorf("R2 public domain must be configured")
	}

	r2Resolver := aws.EndpointResolverWithOptionsFunc(func(service, region string, options ...interface{}) (aws.Endpoint, error) {
		return aws.Endpoint{
			URL: fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountId),
		}, nil
	})

	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithEndpointResolverWithOptions(r2Resolver),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")),
		config.WithRegion("auto"),
	)
	if err != nil {
		return "", err
	}

	client := s3.NewFromConfig(cfg)

	if contentType == "" {
		contentType = "application/octet-stream"
	}

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(bucketName),
		Key:         aws.String(filename),
		Body:        file,
		ContentType: aws.String(contentType),
	})
	if err != nil {
		return "", err
	}

	// Ensure the public domain doesn't have a trailing slash
	publicDomain = strings.TrimRight(publicDomain, "/")
	if !strings.HasPrefix(publicDomain, "http") {
		publicDomain = "https://" + publicDomain
	}

	return fmt.Sprintf("%s/%s", publicDomain, filename), nil
}

func uploadToSupabase(file io.Reader, filename string, contentType string) (string, error) {
	var supabaseUrl, supabaseKey, bucketName string

	rows, err := db.Instance.Query(`
		SELECT key, value FROM system_configs 
		WHERE key IN ('supabase_storage_url', 'supabase_storage_key', 'supabase_storage_bucket')
	`)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		switch k {
		case "supabase_storage_url":
			supabaseUrl = v
		case "supabase_storage_key":
			supabaseKey = v
		case "supabase_storage_bucket":
			bucketName = v
		}
	}

	if supabaseUrl == "" || supabaseKey == "" || bucketName == "" {
		return "", fmt.Errorf("Supabase Storage não configurado corretamente")
	}

	// Remove trailing slash from URL if present
	supabaseUrl = strings.TrimRight(supabaseUrl, "/")

	uploadUrl := fmt.Sprintf("%s/storage/v1/object/%s/%s", supabaseUrl, bucketName, filename)

	req, err := http.NewRequest("POST", uploadUrl, file)
	if err != nil {
		return "", err
	}

	if contentType == "" {
		contentType = "application/octet-stream"
	}

	req.Header.Set("Authorization", "Bearer "+supabaseKey)
	req.Header.Set("Content-Type", contentType)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("Erro no Supabase: %s - %s", resp.Status, string(body))
	}

	// Supabase public URL format: {supabaseUrl}/storage/v1/object/public/{bucketName}/{filename}
	publicUrl := fmt.Sprintf("%s/storage/v1/object/public/%s/%s", supabaseUrl, bucketName, filename)

	return publicUrl, nil
}

type TestSupabasePayload struct {
	URL        string `json:"supabase_storage_url"`
	Key        string `json:"supabase_storage_key"`
	BucketName string `json:"supabase_storage_bucket"`
}

func TestSupabaseConnectionHandler(w http.ResponseWriter, r *http.Request) {
	var payload TestSupabasePayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}

	if payload.URL == "" || payload.Key == "" || payload.BucketName == "" {
		http.Error(w, "Credenciais incompletas. Preencha todos os campos.", http.StatusBadRequest)
		return
	}

	supabaseUrl := strings.TrimRight(payload.URL, "/")

	// Test by getting bucket details
	testUrl := fmt.Sprintf("%s/storage/v1/bucket/%s", supabaseUrl, payload.BucketName)

	req, err := http.NewRequest("GET", testUrl, nil)
	if err != nil {
		http.Error(w, "Erro ao criar requisição HTTP", http.StatusInternalServerError)
		return
	}

	req.Header.Set("Authorization", "Bearer "+payload.Key)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "Erro de rede ao conectar com o Supabase: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		http.Error(w, fmt.Sprintf("Supabase retornou erro %s: %s", resp.Status, string(body)), http.StatusBadRequest)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Conexão bem-sucedida!"))
}

type TestR2Payload struct {
	AccountID  string `json:"r2_account_id"`
	BucketName string `json:"r2_bucket"`
	AccessKey  string `json:"r2_access_key"`
	SecretKey  string `json:"r2_secret_key"`
}

func TestR2ConnectionHandler(w http.ResponseWriter, r *http.Request) {
	var payload TestR2Payload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}

	if payload.AccountID == "" || payload.BucketName == "" || payload.AccessKey == "" || payload.SecretKey == "" {
		http.Error(w, "Credenciais incompletas. Preencha todos os campos.", http.StatusBadRequest)
		return
	}

	r2Resolver := aws.EndpointResolverWithOptionsFunc(func(service, region string, options ...interface{}) (aws.Endpoint, error) {
		return aws.Endpoint{
			URL: fmt.Sprintf("https://%s.r2.cloudflarestorage.com", payload.AccountID),
		}, nil
	})

	cfg, err := config.LoadDefaultConfig(r.Context(),
		config.WithEndpointResolverWithOptions(r2Resolver),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(payload.AccessKey, payload.SecretKey, "")),
		config.WithRegion("auto"),
	)
	if err != nil {
		http.Error(w, "Erro ao configurar AWS SDK: "+err.Error(), http.StatusInternalServerError)
		return
	}

	client := s3.NewFromConfig(cfg)

	// Test by checking bucket existence / getting bucket location
	_, err = client.HeadBucket(r.Context(), &s3.HeadBucketInput{
		Bucket: aws.String(payload.BucketName),
	})

	if err != nil {
		http.Error(w, "Erro de conexão com o bucket R2: "+err.Error(), http.StatusBadGateway)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Conexão com R2 bem-sucedida!"))
}

func DeleteFromSupabase(filename string) error {
	var supabaseUrl, supabaseKey, bucketName string

	rows, err := db.Instance.Query(`
		SELECT key, value FROM system_configs 
		WHERE key IN ('supabase_storage_url', 'supabase_storage_key', 'supabase_storage_bucket')
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		switch k {
		case "supabase_storage_url":
			supabaseUrl = v
		case "supabase_storage_key":
			supabaseKey = v
		case "supabase_storage_bucket":
			bucketName = v
		}
	}

	if supabaseUrl == "" || supabaseKey == "" || bucketName == "" {
		return fmt.Errorf("Supabase Storage não configurado")
	}

	supabaseUrl = strings.TrimRight(supabaseUrl, "/")
	deleteUrl := fmt.Sprintf("%s/storage/v1/object/%s/%s", supabaseUrl, bucketName, filename)

	req, err := http.NewRequest("DELETE", deleteUrl, nil)
	if err != nil {
		return err
	}

	req.Header.Set("Authorization", "Bearer "+supabaseKey)

	client := &http.Client{Timeout: 15 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	if res.StatusCode >= 400 {
		return fmt.Errorf("Erro ao deletar: status %d", res.StatusCode)
	}
	return nil
}

func DeleteFromR2(ctx context.Context, filename string) error {
	var accountId, accessKey, secretKey, bucketName string

	rows, err := db.Instance.Query(`
		SELECT key, value FROM system_configs 
		WHERE key IN ('r2_account_id', 'r2_access_key', 'r2_secret_key', 'r2_bucket')
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		switch k {
		case "r2_account_id":
			accountId = v
		case "r2_access_key":
			accessKey = v
		case "r2_secret_key":
			secretKey = v
		case "r2_bucket":
			bucketName = v
		}
	}

	if accountId == "" || accessKey == "" || secretKey == "" || bucketName == "" {
		return fmt.Errorf("R2 não configurado")
	}

	r2Resolver := aws.EndpointResolverWithOptionsFunc(func(service, region string, options ...interface{}) (aws.Endpoint, error) {
		return aws.Endpoint{
			URL: fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountId),
		}, nil
	})

	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithEndpointResolverWithOptions(r2Resolver),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")),
		config.WithRegion("auto"),
	)
	if err != nil {
		return err
	}

	client := s3.NewFromConfig(cfg)
	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(filename),
	})
	return err
}
