-- The OOMKill scenario no longer names a pod (oomkill_pod / oomkill_seconds);
-- it raises demo_settings.reconcile_working_set_mb, and the pod that holds
-- the inventory-reconcile lease is OOMKilled. Drop the old columns.
ALTER TABLE demo_settings
    DROP COLUMN IF EXISTS oomkill_pod,
    DROP COLUMN IF EXISTS oomkill_seconds;
