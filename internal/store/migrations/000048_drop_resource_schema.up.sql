-- Resource is gone (ticket "删除 Resource 表、文档与内部命名"): every
-- Resource has been backfilled into a read-only Volume before this migration
-- runs (api.Migrate), so the tables only it owns go. The object store keeps
-- the Generations the backfill wrote; cas_objects, generations and manifests
-- are Volume and Snapshot infrastructure.

-- Children first: resource_version_objects, uploads and sandbox_resources
-- all reference the tables below.
DROP TABLE resource_version_objects;
DROP TABLE uploads;
DROP TABLE sandbox_resources;

-- resources.current_version_id and resource_versions.resource_id reference
-- each other, so the constraint goes before either table.
ALTER TABLE resources DROP CONSTRAINT resources_current_version;
DROP TABLE resource_versions;
DROP TABLE resources;
