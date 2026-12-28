package db

import (
	_ "embed"
	"fmt"
	"sync"
)

//go:embed schema_blobstore.sql
var blobstoreSchemaSQL string

// blobstoreSchemaReady 记录某个连接池已经应用过统一 BlobStore DDL
// （与 quotaSchemaReady 同口径，键是底层 *sql.DB 指针，并需在
// db/role.go markRuntimeSchemasReady 登记，见 db/schema_ready_test.go）。
var blobstoreSchemaReady sync.Map

// EnsureBlobStoreSchema 幂等应用 blobstore_refs / blobstore_task_quotas DDL。
// 启动期由 db.Open 的迁移连接调用；运行期懒执行命中就绪标记即空操作。
func (d *DB) EnsureBlobStoreSchema() error {
	if _, ok := blobstoreSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(blobstoreSchemaSQL); err != nil {
		return fmt.Errorf("应用统一 blobstore schema 失败: %w", err)
	}
	blobstoreSchemaReady.Store(d.DB, struct{}{})
	return nil
}
