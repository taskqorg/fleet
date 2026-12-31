package updatedrain

// TriggerDropMigrationID is the sole migration covered by first-start approval.
const TriggerDropMigrationID = "20261230T1411Z_drop_trigger_task_project"

// TriggerDropDatabase identifies the live PDS18 database used by the backup and
// local peer ledger check. It is distinct from the configured startup URL.
const (
	TriggerDropDatabase       = "fleet"
	TriggerDropDatabaseRole   = "fleet"
	TriggerDropDatabaseSocket = "/var/run/postgresql"
	TriggerDropDatabasePort   = "5432"
)
