CREATE INDEX content_external_ids_id_idx ON content_external_ids USING btree (tenant_id, entity, id);
