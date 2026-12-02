-- +goose Up
-- Allow user and hospital MD self-deletion without breaking historical ride rows
-- or cascading onto shared hospital portal staff / custom roles.

ALTER TABLE rides ALTER COLUMN user_id DROP NOT NULL;
ALTER TABLE rides DROP CONSTRAINT IF EXISTS rides_user_id_fkey;
ALTER TABLE rides ADD CONSTRAINT rides_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL;

ALTER TABLE hospital_receptionists ALTER COLUMN created_by_md_id DROP NOT NULL;
ALTER TABLE hospital_receptionists DROP CONSTRAINT IF EXISTS hospital_receptionists_created_by_md_id_fkey;
ALTER TABLE hospital_receptionists ADD CONSTRAINT hospital_receptionists_created_by_md_id_fkey
    FOREIGN KEY (created_by_md_id) REFERENCES hospital_mds(id) ON DELETE SET NULL;

ALTER TABLE hospital_staff_roles ALTER COLUMN created_by_md_id DROP NOT NULL;
ALTER TABLE hospital_staff_roles DROP CONSTRAINT IF EXISTS hospital_staff_roles_created_by_md_id_fkey;
ALTER TABLE hospital_staff_roles ADD CONSTRAINT hospital_staff_roles_created_by_md_id_fkey
    FOREIGN KEY (created_by_md_id) REFERENCES hospital_mds(id) ON DELETE SET NULL;

-- +goose Down
-- Note: Down fails if rows with NULL user_id or created_by_md_id exist.
ALTER TABLE hospital_staff_roles DROP CONSTRAINT IF EXISTS hospital_staff_roles_created_by_md_id_fkey;
ALTER TABLE hospital_staff_roles ADD CONSTRAINT hospital_staff_roles_created_by_md_id_fkey
    FOREIGN KEY (created_by_md_id) REFERENCES hospital_mds(id) ON DELETE CASCADE;

ALTER TABLE hospital_receptionists DROP CONSTRAINT IF EXISTS hospital_receptionists_created_by_md_id_fkey;
ALTER TABLE hospital_receptionists ADD CONSTRAINT hospital_receptionists_created_by_md_id_fkey
    FOREIGN KEY (created_by_md_id) REFERENCES hospital_mds(id) ON DELETE CASCADE;

ALTER TABLE rides DROP CONSTRAINT IF EXISTS rides_user_id_fkey;
ALTER TABLE rides ADD CONSTRAINT rides_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES users(id);
