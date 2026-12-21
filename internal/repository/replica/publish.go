package replica

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"clustta/internal/chunk_service"
	"clustta/internal/repository"
	pb "clustta/internal/repository/repositorypb"
	"clustta/internal/repository/sync_service"
	"clustta/internal/utils"

	"github.com/jmoiron/sqlx"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

var (
	ErrInvalidPublish    = errors.New("invalid publish request")
	ErrRevisionConflict  = errors.New("revision_conflict")
	ErrOperationConflict = errors.New("operation_conflict")
	ErrForbidden         = errors.New("forbidden")
)

type PublishConflictError struct {
	Result *sync_service.WriteResult
}

func (e *PublishConflictError) Error() string {
	return "publish conflict"
}

var allowedSettingKeys = map[string]bool{
	"project_icon":            true,
	"is_closed":               true,
	"ignore_list":             true,
	"project_preview":         true,
	"project_script_settings": true,
	"dcc_prelaunch_hooks":     true,
}

const createReceiptTableSQL = `
CREATE TABLE IF NOT EXISTS replica_publish_receipt (
	subject TEXT NOT NULL,
	operation_id TEXT NOT NULL,
	intent_hash TEXT NOT NULL,
	receipt BLOB NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (subject, operation_id)
);`

func ensureReceiptTable(tx *sqlx.Tx) error {
	_, err := tx.Exec(createReceiptTableSQL)
	return err
}

func publishIntentHash(req *pb.ReplicaPublishRequest) (string, error) {
	wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(wire)
	return hex.EncodeToString(sum[:]), nil
}

func loadReceipt(tx *sqlx.Tx, subject, operationID, intentHash string) (*pb.ReplicaPublishReceipt, bool, error) {
	var storedHash string
	var blob []byte
	err := tx.QueryRow(
		"SELECT intent_hash, receipt FROM replica_publish_receipt WHERE subject = ? AND operation_id = ?",
		subject, operationID,
	).Scan(&storedHash, &blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if storedHash != intentHash {
		return nil, false, ErrOperationConflict
	}
	receipt := &pb.ReplicaPublishReceipt{}
	if err := proto.Unmarshal(blob, receipt); err != nil {
		return nil, false, err
	}
	return receipt, true, nil
}

func Publish(
	ctx context.Context,
	tx *sqlx.Tx,
	expectedProjectID, subject, apiVersion string,
	bypassAuth bool,
	req *pb.ReplicaPublishRequest,
) (*pb.ReplicaPublishReceipt, error) {
	if req == nil || req.ContractVersion != ContractVersion {
		return nil, fmt.Errorf("%w: unsupported contract version", ErrInvalidPublish)
	}
	if req.ProjectId == "" || req.OperationId == "" || req.ExpectedSyncToken == "" {
		return nil, fmt.Errorf("%w: missing required identifiers", ErrInvalidPublish)
	}
	projectID, err := utils.GetProjectId(tx)
	if err != nil {
		return nil, err
	}
	if projectID == "" || projectID != req.ProjectId || (expectedProjectID != "" && expectedProjectID != projectID) {
		return nil, ErrIdentity
	}
	if err := ensureReceiptTable(tx); err != nil {
		return nil, err
	}
	intentHash, err := publishIntentHash(req)
	if err != nil {
		return nil, err
	}
	if receipt, found, err := loadReceipt(tx, subject, req.OperationId, intentHash); err != nil {
		return nil, err
	} else if found {
		if err := authorizeReceiptReplay(tx, subject, bypassAuth, receipt); err != nil {
			return nil, err
		}
		return receipt, nil
	}
	currentToken, err := utils.GetProjectSyncToken(tx)
	if err != nil {
		return nil, err
	}
	if currentToken == "" || currentToken != req.ExpectedSyncToken {
		return nil, ErrRevisionConflict
	}
	if err := validateSettings(req.Settings); err != nil {
		return nil, err
	}
	rows := req.Rows
	if rows == nil {
		rows = &pb.ProjectData{}
	}
	if err := sync_service.PreserveCanonicalFieldsForAPI(tx, apiVersion, rows); err != nil {
		return nil, err
	}
	projectData := projectDataFromPb(rows, req.Deletions)
	if !bypassAuth {
		member, err := repository.GetUser(tx, subject)
		if err != nil {
			return nil, ErrForbidden
		}
		if len(req.Settings) > 0 && !member.Role.ManageProjectSettings {
			return nil, fmt.Errorf("%w: manage_project_settings required", ErrForbidden)
		}
	}
	if err := sync_service.AuthorizeProjectDataWriteForAPI(tx, subject, bypassAuth, apiVersion, projectData); err != nil {
		var permErr *sync_service.PermissionError
		if errors.As(err, &permErr) {
			return nil, fmt.Errorf("%w: %s", ErrForbidden, permErr.Error())
		}
		return nil, err
	}
	conflicts, err := sync_service.CheckForConflicts(tx, projectData)
	if err != nil {
		return nil, err
	}
	if !conflicts.Success {
		return nil, &PublishConflictError{Result: conflicts}
	}
	if err := verifyReferencedAssets(tx, projectData, req.Settings); err != nil {
		return nil, err
	}

	now := utils.GetEpochTime()
	if err := applyPublishRows(ctx, tx, rows, now); err != nil {
		return nil, err
	}
	var acceptedDeletions []*pb.Tomb
	if len(projectData.Tombs) > 0 {
		for i := range projectData.Tombs {
			projectData.Tombs[i].Mtime = int(now)
		}
		if err := repository.AddItemsToTomb(tx, projectData.Tombs); err != nil {
			return nil, err
		}
		acceptedDeletions, err = readAcceptedDeletions(ctx, tx, req.Deletions)
		if err != nil {
			return nil, err
		}
	}
	acceptedSettings, err := applyPublishSettings(tx, req.Settings, now)
	if err != nil {
		return nil, err
	}

	newToken := utils.GenerateToken()
	if err := utils.SetProjectSyncToken(tx, newToken); err != nil {
		return nil, err
	}
	acceptedRows, err := readAcceptedRows(ctx, tx, rows)
	if err != nil {
		return nil, err
	}
	receipt := &pb.ReplicaPublishReceipt{
		ContractVersion:   ContractVersion,
		ProjectId:         projectID,
		OperationId:       req.OperationId,
		PreviousSyncToken: currentToken,
		SyncToken:         newToken,
		AcceptedRows:      acceptedRows,
		AcceptedDeletions: acceptedDeletions,
		AcceptedSettings:  acceptedSettings,
	}
	if proto.Size(receipt) > MaxMetadataBytes {
		return nil, errors.New("publish receipt exceeds metadata limit")
	}
	receiptBlob, err := proto.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(
		`INSERT INTO replica_publish_receipt (subject, operation_id, intent_hash, receipt, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		subject, req.OperationId, intentHash, receiptBlob, now,
	); err != nil {
		return nil, err
	}
	return receipt, nil
}

func validateSettings(settings []*pb.ReplicaSetting) error {
	seen := make(map[string]bool, len(settings))
	for _, s := range settings {
		if s == nil || !allowedSettingKeys[s.Key] {
			return fmt.Errorf("%w: unsupported setting key", ErrInvalidPublish)
		}
		if seen[s.Key] {
			return fmt.Errorf("%w: duplicate setting key %s", ErrInvalidPublish, s.Key)
		}
		seen[s.Key] = true
	}
	return nil
}

func verifyReferencedAssets(tx *sqlx.Tx, data sync_service.ProjectData, settings []*pb.ReplicaSetting) error {
	chunks := collectChunkHashes(data)
	if len(chunks) > 0 {
		missing, err := chunk_service.GetNonExistingChunks(tx, chunks)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return fmt.Errorf("%w: missing chunks", ErrInvalidPublish)
		}
	}
	previews := collectPreviewHashes(data, settings)
	if len(previews) > 0 {
		missing, err := repository.GetNonExistingPreviews(tx, previews)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return fmt.Errorf("%w: missing previews", ErrInvalidPublish)
		}
	}
	return nil
}

func collectChunkHashes(data sync_service.ProjectData) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(raw string) {
		if raw == "" {
			return
		}
		for _, h := range strings.Split(raw, ",") {
			if h != "" && !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	for _, cp := range data.AssetsCheckpoints {
		add(cp.Chunks)
	}
	for _, tpl := range data.Templates {
		add(tpl.Chunks)
	}
	return out
}

func collectPreviewHashes(data sync_service.ProjectData, settings []*pb.ReplicaSetting) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(h string) {
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	add(data.ProjectPreview)
	for _, s := range settings {
		if s.Key == "project_preview" && len(s.Value) > 0 {
			add(string(s.Value))
		}
	}
	for _, a := range data.Assets {
		add(a.PreviewId)
	}
	for _, c := range data.Collections {
		add(c.PreviewId)
	}
	for _, cp := range data.AssetsCheckpoints {
		add(cp.PreviewId)
	}
	return out
}

func projectDataFromPb(rows *pb.ProjectData, deletions []*pb.Tomb) sync_service.ProjectData {
	return sync_service.ProjectData{
		ProjectPreview:                rows.ProjectPreview,
		ProjectConfigs:                repository.FromPbProjectConfigs(rows.ProjectConfigs),
		CollectionTypes:               repository.FromPbCollectionTypes(rows.CollectionTypes),
		Collections:                   repository.FromPbCollections(rows.Collections),
		CollectionAssignees:           repository.FromPbCollectionAssignees(rows.CollectionAssignees),
		AssetTypes:                    repository.FromPbAssetTypes(rows.AssetTypes),
		Assets:                        repository.FromPbAssets(rows.Assets),
		AssetsCheckpoints:             repository.FromPbCheckpoints(rows.AssetsCheckpoints),
		AssetDependencies:             repository.FromPbAssetDependencies(rows.AssetDependencies),
		AssetCheckpointTags:           repository.FromPbAssetCheckpointTags(rows.AssetCheckpointTags),
		CollectionDependencies:        repository.FromPbCollectionDependencies(rows.CollectionDependencies),
		Statuses:                      repository.FromPbStatuses(rows.Statuses),
		DependencyTypes:               repository.FromPbDependencyTypes(rows.DependencyTypes),
		Users:                         repository.FromPbUsers(rows.Users),
		Roles:                         repository.FromPbRoles(rows.Roles),
		Templates:                     repository.FromPbTemplates(rows.Templates),
		Workflows:                     repository.FromPbWorkflows(rows.Workflows),
		WorkflowLinks:                 repository.FromPbWorkflowLinks(rows.WorkflowLinks),
		WorkflowCollections:           repository.FromPbWorkflowCollections(rows.WorkflowCollections),
		WorkflowAssets:                repository.FromPbWorkflowAssets(rows.WorkflowAssets),
		Tags:                          repository.FromPbTags(rows.Tags),
		AssetsTags:                    repository.FromPbAssetTags(rows.AssetsTags),
		IntegrationProjects:           repository.FromPbIntegrationProjects(rows.IntegrationProjects),
		IntegrationCollectionMappings: repository.FromPbIntegrationCollectionMappings(rows.IntegrationCollectionMappings),
		IntegrationAssetMappings:      repository.FromPbIntegrationAssetMappings(rows.IntegrationAssetMappings),
		Tombs:                         repository.FromPbTombs(deletions),
	}
}

func applyPublishRows(ctx context.Context, tx *sqlx.Tx, rows *pb.ProjectData, now int64) error {
	msg := rows.ProtoReflect()
	for _, t := range tables {
		field := msg.Descriptor().Fields().ByNumber(t.field)
		list := msg.Get(field).List()
		if list.Len() == 0 {
			continue
		}
		items := make([]protoreflect.Message, list.Len())
		for i := 0; i < list.Len(); i++ {
			items[i] = list.Get(i).Message()
		}
		if t.name == "collection" {
			items = sortCollectionsByDepth(items)
		}
		for _, item := range items {
			if err := upsertRow(ctx, tx, t.name, item, now); err != nil {
				return fmt.Errorf("apply %s: %w", t.name, err)
			}
		}
	}
	return nil
}

func sortCollectionsByDepth(items []protoreflect.Message) []protoreflect.Message {
	byID := make(map[string]protoreflect.Message, len(items))
	parentOf := make(map[string]string, len(items))
	for _, item := range items {
		desc := item.Descriptor()
		id := item.Get(desc.Fields().ByName("id")).String()
		byID[id] = item
		parentOf[id] = item.Get(desc.Fields().ByName("parent_id")).String()
	}
	visited := make(map[string]bool, len(items))
	out := make([]protoreflect.Message, 0, len(items))
	var visit func(id string)
	visit = func(id string) {
		if visited[id] {
			return
		}
		visited[id] = true
		if parentID := parentOf[id]; parentID != "" {
			if _, ok := byID[parentID]; ok {
				visit(parentID)
			}
		}
		if item, ok := byID[id]; ok {
			out = append(out, item)
		}
	}
	for _, item := range items {
		visit(item.Get(item.Descriptor().Fields().ByName("id")).String())
	}
	return out
}

func upsertRow(ctx context.Context, tx *sqlx.Tx, scope string, row protoreflect.Message, now int64) error {
	cols := columns(scope, row.Descriptor())
	id := row.Get(row.Descriptor().Fields().ByName("id")).String()
	if id == "" {
		return fmt.Errorf("%w: empty %s id", ErrInvalidPublish, scope)
	}
	colNames := make([]string, 0, len(cols)+1)
	placeholders := make([]string, 0, len(cols)+1)
	updates := make([]string, 0, len(cols)+1)
	args := make([]any, 0, len(cols)+1)

	for _, col := range cols {
		colNames = append(colNames, col.name)
		placeholders = append(placeholders, "?")
		args = append(args, fieldSQLValue(scope, row, col, now))
		if col.name != "id" {
			updates = append(updates, fmt.Sprintf("%s = excluded.%s", col.name, col.name))
		}
	}
	colNames = append(colNames, "synced")
	placeholders = append(placeholders, "1")
	updates = append(updates, "synced = 1")

	query := fmt.Sprintf(
		"INSERT INTO %s (%s) VALUES (%s) ON CONFLICT(id) DO UPDATE SET %s",
		scope,
		strings.Join(colNames, ", "),
		strings.Join(placeholders, ", "),
		strings.Join(updates, ", "),
	)
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	if scope == "user" {
		if err := repository.RemoveItemFromTomb(tx, id, "user"); err != nil {
			return err
		}
	}
	// Reset synced=1 if an AFTER UPDATE trigger fired on mtime change.
	_, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET synced = 1 WHERE id = ?", scope), id)
	return err
}

func fieldSQLValue(scope string, row protoreflect.Message, col column, now int64) any {
	val := row.Get(col.field)
	if col.field.HasOptionalKeyword() && !row.Has(col.field) {
		return nil
	}
	if col.field.Kind() == protoreflect.StringKind && val.String() == "" {
		if scope == "asset_dependency" && (col.name == "checkpoint_id" || col.name == "asset_checkpoint_tag_id") {
			return nil
		}
		if scope == "asset_checkpoint" && col.name == "source_checkpoint_id" {
			return nil
		}
	}
	switch col.field.Kind() {
	case protoreflect.BytesKind:
		return val.Bytes()
	case protoreflect.StringKind:
		return val.String()
	case protoreflect.Int64Kind:
		n := val.Int()
		if col.name == "mtime" && n == 0 {
			return now
		}
		return n
	case protoreflect.BoolKind:
		if val.Bool() {
			return 1
		}
		return 0
	default:
		return val.Interface()
	}
}

func applyPublishSettings(tx *sqlx.Tx, settings []*pb.ReplicaSetting, now int64) ([]*pb.ReplicaSetting, error) {
	accepted := make([]*pb.ReplicaSetting, 0, len(settings))
	for _, s := range settings {
		if s.Value == nil {
			if _, err := tx.Exec("DELETE FROM config WHERE name = ?", s.Key); err != nil {
				return nil, err
			}
			accepted = append(accepted, &pb.ReplicaSetting{Key: s.Key})
			continue
		}
		mtime := now
		if s.Mtime != nil && *s.Mtime > 0 {
			mtime = *s.Mtime
		}
		if _, err := tx.Exec(
			`INSERT INTO config (name, value, mtime, synced) VALUES (?, ?, ?, 1)
			 ON CONFLICT(name) DO UPDATE SET value = excluded.value, mtime = excluded.mtime, synced = 1`,
			s.Key, string(s.Value), mtime,
		); err != nil {
			return nil, err
		}
		accepted = append(accepted, &pb.ReplicaSetting{
			Key:   s.Key,
			Value: append([]byte(nil), s.Value...),
			Mtime: &mtime,
		})
	}
	return accepted, nil
}

func readAcceptedRows(ctx context.Context, tx *sqlx.Tx, submitted *pb.ProjectData) (*pb.ProjectData, error) {
	accepted := &pb.ProjectData{}
	srcMsg := submitted.ProtoReflect()
	remaining := MaxMetadataBytes
	for _, t := range tables {
		field := srcMsg.Descriptor().Fields().ByNumber(t.field)
		list := srcMsg.Get(field).List()
		if list.Len() == 0 {
			continue
		}
		ids := make([]any, 0, list.Len())
		placeholders := make([]string, 0, list.Len())
		for i := 0; i < list.Len(); i++ {
			row := list.Get(i).Message()
			id := row.Get(row.Descriptor().Fields().ByName("id")).String()
			ids = append(ids, id)
			placeholders = append(placeholders, "?")
		}
		predicate := "id IN (" + strings.Join(placeholders, ",") + ")"
		if err := readTable(ctx, tx, accepted, t, predicate, ids, &remaining); err != nil {
			return nil, err
		}
	}
	return accepted, nil
}

func authorizeReceiptReplay(tx *sqlx.Tx, subject string, bypassAuth bool, receipt *pb.ReplicaPublishReceipt) error {
	if bypassAuth {
		return nil
	}
	member, err := repository.GetUser(tx, subject)
	if err != nil {
		return ErrForbidden
	}
	if len(receipt.AcceptedSettings) > 0 && !member.Role.ManageProjectSettings {
		return fmt.Errorf("%w: manage_project_settings required", ErrForbidden)
	}
	return nil
}

func readAcceptedDeletions(ctx context.Context, tx *sqlx.Tx, deletions []*pb.Tomb) ([]*pb.Tomb, error) {
	accepted := make([]*pb.Tomb, 0, len(deletions))
	for _, d := range deletions {
		if d == nil {
			continue
		}
		var mtime int64
		if err := tx.GetContext(ctx, &mtime, "SELECT mtime FROM tomb WHERE id = ? AND table_name = ?", d.Id, d.TableName); err != nil {
			return nil, err
		}
		accepted = append(accepted, &pb.Tomb{
			TableName: d.TableName,
			Id:        d.Id,
			Mtime:     mtime,
		})
	}
	return accepted, nil
}
