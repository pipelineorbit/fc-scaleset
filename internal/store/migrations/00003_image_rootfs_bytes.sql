-- The root file system size of a scale set's current image, as its
-- manifest declares, so a disk lowered below it makes the scale set
-- unschedulable without fetching the manifest again.

-- +goose Up
ALTER TABLE scale_sets ADD COLUMN image_rootfs_bytes INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE scale_sets DROP COLUMN image_rootfs_bytes;
