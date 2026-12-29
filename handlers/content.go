package handlers

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/fernandoamerico/dimy/db"
	"github.com/fernandoamerico/dimy/models"
	"github.com/google/uuid"
)

// GetCollectionBySlugHandler returns a collection with fields by its slug
func GetCollectionBySlugHandler(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if slug == "" {
		http.Error(w, "Slug é obrigatório", http.StatusBadRequest)
		return
	}

	var col models.SchemaCollection
	var icon sql.NullString
	var metadata sql.NullString
	var createdAt, updatedAt string

	err := db.Instance.QueryRow("SELECT id, name, slug, icon, metadata, created_at, updated_at FROM schema_collections WHERE slug = $1", slug).
		Scan(&col.ID, &col.Name, &col.Slug, &icon, &metadata, &createdAt, &updatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			http.Error(w, "Coleção não encontrada", http.StatusNotFound)
		} else {
			http.Error(w, "Erro ao buscar coleção", http.StatusInternalServerError)
		}
		return
	}

	if icon.Valid {
		col.Icon = &icon.String
	}
	if metadata.Valid {
		col.Metadata = &metadata.String
	}

	status, msg := checkCollectionAccess(r, metadata)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}
	col.CreatedAt = parseDate(createdAt)
	col.UpdatedAt = parseDate(updatedAt)

	col.Fields = fetchSchemaFields(col.ID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(col)
}

// GetDocumentsHandler returns documents of a collection
func GetDocumentsHandler(w http.ResponseWriter, r *http.Request) {
	collectionID := r.URL.Query().Get("collectionId")
	if collectionID == "" {
		http.Error(w, "collectionId é obrigatório", http.StatusBadRequest)
		return
	}

	var metadata sql.NullString
	err := db.Instance.QueryRow("SELECT metadata FROM schema_collections WHERE id = $1", collectionID).Scan(&metadata)
	if err != nil {
		http.Error(w, "Coleção não encontrada", http.StatusNotFound)
		return
	}

	status, msg := checkCollectionAccess(r, metadata)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	where, orderBy, args, err := documentFilter(r.URL.Query(), collectionID, GetUserRole(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var total int
	if err := db.Instance.QueryRow("SELECT COUNT(*) FROM documents WHERE "+where, args...).Scan(&total); err != nil {
		http.Error(w, "Erro ao buscar documentos", http.StatusInternalServerError)
		return
	}

	query := "SELECT id, collection_id, data, created_at, updated_at FROM documents WHERE " + where + " ORDER BY " + orderBy

	if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 {
		args = append(args, limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
		if page, _ := strconv.Atoi(r.URL.Query().Get("page")); page > 1 {
			args = append(args, (page-1)*limit)
			query += fmt.Sprintf(" OFFSET $%d", len(args))
		}
	}

	rows, err := db.Instance.Query(query, args...)
	if err != nil {
		http.Error(w, "Erro ao buscar documentos", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var documents []map[string]interface{}
	for rows.Next() {
		var doc models.Document
		var createdAt, updatedAt string
		if err := rows.Scan(&doc.ID, &doc.CollectionID, &doc.Data, &createdAt, &updatedAt); err != nil {
			continue
		}

		var parsedData map[string]interface{}
		json.Unmarshal([]byte(doc.Data), &parsedData)

		docMap := map[string]interface{}{
			"id":           doc.ID,
			"collectionId": doc.CollectionID,
			"createdAt":    createdAt,
			"updatedAt":    updatedAt,
			"data":         parsedData,
		}
		documents = append(documents, docMap)
	}

	if documents == nil {
		documents = []map[string]interface{}{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	json.NewEncoder(w).Encode(documents)
}

// GetDocumentHandler returns a single document by ID
func GetDocumentHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "ID é obrigatório", http.StatusBadRequest)
		return
	}

	var doc models.Document
	var createdAt, updatedAt string
	var collectionMetadata sql.NullString

	query := "SELECT d.id, d.collection_id, d.data, d.created_at, d.updated_at, c.metadata FROM documents d JOIN schema_collections c ON d.collection_id = c.id WHERE d.id = $1"
	if !canSeeDrafts(GetUserRole(r)) {
		query += " AND " + publishedOnly()
	}

	err := db.Instance.QueryRow(query, id).
		Scan(&doc.ID, &doc.CollectionID, &doc.Data, &createdAt, &updatedAt, &collectionMetadata)
	if err != nil {
		if err == sql.ErrNoRows {
			http.Error(w, "Documento não encontrado", http.StatusNotFound)
		} else {
			http.Error(w, "Erro ao buscar documento", http.StatusInternalServerError)
		}
		return
	}

	status, msg := checkCollectionAccess(r, collectionMetadata)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	var parsedData map[string]interface{}
	json.Unmarshal([]byte(doc.Data), &parsedData)

	docMap := map[string]interface{}{
		"id":           doc.ID,
		"collectionId": doc.CollectionID,
		"createdAt":    createdAt,
		"updatedAt":    updatedAt,
		"data":         parsedData,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(docMap)
}

type SaveDocumentPayload struct {
	CollectionID string                 `json:"collectionId"`
	Data         map[string]interface{} `json:"data"`
}

// CreateDocumentHandler creates a new document
func CreateDocumentHandler(w http.ResponseWriter, r *http.Request) {
	var payload SaveDocumentPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}

	if payload.CollectionID == "" || payload.Data == nil {
		http.Error(w, "collectionId e data são obrigatórios", http.StatusBadRequest)
		return
	}
	if !collectionExists(payload.CollectionID) {
		http.Error(w, "Coleção não encontrada", http.StatusBadRequest)
		return
	}

	dataBytes, _ := json.Marshal(payload.Data)
	docID := uuid.NewString()

	_, err := db.Instance.Exec(
		"INSERT INTO documents (id, collection_id, data, created_at, updated_at) VALUES ($1, $2, $3, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)",
		docID, payload.CollectionID, string(dataBytes),
	)
	if err != nil {
		http.Error(w, "Erro ao criar documento", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "id": docID})
}

// UpdateDocumentHandler updates a document
func UpdateDocumentHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "ID é obrigatório", http.StatusBadRequest)
		return
	}

	var payload SaveDocumentPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}

	if payload.Data == nil {
		http.Error(w, "data é obrigatório", http.StatusBadRequest)
		return
	}
	if payload.CollectionID != "" && !collectionExists(payload.CollectionID) {
		http.Error(w, "Coleção não encontrada", http.StatusBadRequest)
		return
	}
	dataBytes, _ := json.Marshal(payload.Data)

	res, err := db.Instance.Exec(
		"UPDATE documents SET collection_id = COALESCE(NULLIF($1, ''), collection_id), data = $2, updated_at = CURRENT_TIMESTAMP WHERE id = $3",
		payload.CollectionID, string(dataBytes), id,
	)
	if err != nil {
		http.Error(w, "Erro ao atualizar documento", http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		http.Error(w, "Documento não encontrado", http.StatusNotFound)
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func collectionExists(id string) bool {
	var found int
	return db.Instance.QueryRow("SELECT 1 FROM schema_collections WHERE id = $1", id).Scan(&found) == nil
}

// DeleteDocumentHandler deletes a document
func DeleteDocumentHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "ID é obrigatório", http.StatusBadRequest)
		return
	}

	_, err := db.Instance.Exec("DELETE FROM documents WHERE id = $1", id)
	if err != nil {
		http.Error(w, "Erro ao remover documento", http.StatusInternalServerError)
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func checkCollectionAccess(r *http.Request, metadata sql.NullString) (int, string) {
	if !metadata.Valid {
		if !IsAuthenticated(r) {
			return http.StatusUnauthorized, "Autenticação necessária"
		}
		return 0, ""
	}

	var meta struct {
		IsActive   *bool   `json:"is_active"`
		IsPublic   *bool   `json:"is_public"`
		Visibility *string `json:"visibility"`
	}

	if err := json.Unmarshal([]byte(metadata.String), &meta); err == nil {
		if meta.IsActive != nil && !*meta.IsActive {
			return http.StatusNotFound, "Coleção desativada"
		}

		isPublic := false
		if meta.IsPublic != nil {
			isPublic = *meta.IsPublic
		} else if meta.Visibility != nil && *meta.Visibility == "public" {
			isPublic = true
		}

		if !isPublic && !IsAuthenticated(r) {
			return http.StatusUnauthorized, "Autenticação necessária"
		}
	} else {
		// Falha no parse do metadata, assume privado por padrão
		if !IsAuthenticated(r) {
			return http.StatusUnauthorized, "Autenticação necessária"
		}
	}

	return 0, ""
}
