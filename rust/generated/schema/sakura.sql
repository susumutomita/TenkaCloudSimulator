CREATE TABLE sakura_disk_scope (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), version INTEGER NOT NULL,
 environment TEXT NOT NULL, project TEXT NOT NULL, zone TEXT NOT NULL, owner TEXT NOT NULL, next_id INTEGER NOT NULL);
CREATE TABLE sakura_disks (
 id INTEGER PRIMARY KEY, generation TEXT NOT NULL UNIQUE, name TEXT NOT NULL, description TEXT NOT NULL,
 size_mb INTEGER NOT NULL, plan_id INTEGER NOT NULL, connection TEXT NOT NULL, created TEXT NOT NULL, modified TEXT NOT NULL);
CREATE TABLE sakura_resources (
 id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL,
 tags TEXT NOT NULL, spec TEXT NOT NULL,
 server INTEGER REFERENCES sakura_servers(id) CHECK(server IS NULL OR kind='interface'),
 created TEXT NOT NULL, modified TEXT NOT NULL, UNIQUE(id,kind));
CREATE TABLE sakura_links (
 id INTEGER NOT NULL REFERENCES sakura_resources(id), kind TEXT NOT NULL,
 target INTEGER CHECK(target IS NOT NULL OR kind='switch'),
 PRIMARY KEY(id,kind), FOREIGN KEY(target,kind) REFERENCES sakura_resources(id,kind));
CREATE UNIQUE INDEX sakura_links_bridge ON sakura_links(target) WHERE kind='bridge';
CREATE TABLE sakura_server_labels (
 id INTEGER PRIMARY KEY REFERENCES sakura_servers(id), tags TEXT NOT NULL, icon INTEGER,
 kind TEXT NOT NULL DEFAULT 'icon' CHECK(kind='icon'), FOREIGN KEY(icon,kind) REFERENCES sakura_resources(id,kind));
CREATE TABLE sakura_disk_labels (
 id INTEGER PRIMARY KEY REFERENCES sakura_disks(id), tags TEXT NOT NULL, icon INTEGER,
 kind TEXT NOT NULL DEFAULT 'icon' CHECK(kind='icon'), FOREIGN KEY(icon,kind) REFERENCES sakura_resources(id,kind));
CREATE TABLE sakura_attachments (
 position INTEGER PRIMARY KEY AUTOINCREMENT, disk INTEGER NOT NULL UNIQUE REFERENCES sakura_disks(id),
 server INTEGER NOT NULL REFERENCES sakura_servers(id));
CREATE TABLE sakura_server_scope (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), version INTEGER NOT NULL,
 environment TEXT NOT NULL, project TEXT NOT NULL, zone TEXT NOT NULL, owner TEXT NOT NULL, next_id INTEGER NOT NULL);
CREATE TABLE sakura_servers (
 id INTEGER PRIMARY KEY, generation TEXT NOT NULL UNIQUE, name TEXT NOT NULL, description TEXT NOT NULL,
 cpu INTEGER NOT NULL, memory_mb INTEGER NOT NULL, created TEXT NOT NULL, modified TEXT NOT NULL);
CREATE TABLE sakura_os_accounts(site TEXT PRIMARY KEY, resource_id TEXT NOT NULL UNIQUE, created TEXT NOT NULL);
CREATE TABLE sakura_os_buckets(name TEXT PRIMARY KEY, site TEXT NOT NULL REFERENCES sakura_os_accounts(site), resource_id TEXT NOT NULL UNIQUE, created TEXT NOT NULL, versioning TEXT NOT NULL DEFAULT '', acl TEXT NOT NULL DEFAULT 'private', cors TEXT NOT NULL DEFAULT '');
CREATE TABLE sakura_os_retired(name TEXT PRIMARY KEY, month TEXT NOT NULL);
CREATE TABLE sakura_os_permissions(id INTEGER PRIMARY KEY AUTOINCREMENT, site TEXT NOT NULL REFERENCES sakura_os_accounts(site) ON DELETE CASCADE, display_name TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE sakura_os_controls(permission INTEGER NOT NULL REFERENCES sakura_os_permissions(id) ON DELETE CASCADE, bucket TEXT NOT NULL REFERENCES sakura_os_buckets(name) ON DELETE CASCADE, can_read INTEGER NOT NULL, can_write INTEGER NOT NULL, created TEXT NOT NULL, PRIMARY KEY(permission,bucket));
CREATE TABLE sakura_os_keys(id TEXT PRIMARY KEY, site TEXT NOT NULL REFERENCES sakura_os_accounts(site) ON DELETE CASCADE, permission INTEGER REFERENCES sakura_os_permissions(id) ON DELETE CASCADE, secret TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE sakura_os_objects(seq INTEGER PRIMARY KEY AUTOINCREMENT, bucket TEXT NOT NULL REFERENCES sakura_os_buckets(name), name TEXT NOT NULL, version TEXT NOT NULL, marker INTEGER NOT NULL, modified TEXT NOT NULL, etag TEXT NOT NULL, size INTEGER NOT NULL, headers TEXT NOT NULL, tags TEXT NOT NULL, acl TEXT NOT NULL, weight INTEGER NOT NULL CHECK(weight=size+octet_length(name)+octet_length(headers)+octet_length(tags)), data BLOB NOT NULL, UNIQUE(bucket,name,version));
CREATE INDEX sakura_os_objects_latest ON sakura_os_objects(bucket,name,seq);
CREATE INDEX sakura_os_objects_usage ON sakura_os_objects(bucket,size,weight);
CREATE TABLE sakura_os_uploads(id TEXT PRIMARY KEY, bucket TEXT NOT NULL REFERENCES sakura_os_buckets(name), name TEXT NOT NULL, headers TEXT NOT NULL, tags TEXT NOT NULL, acl TEXT NOT NULL, created TEXT NOT NULL, weight INTEGER NOT NULL CHECK(weight=octet_length(name)+octet_length(headers)+octet_length(tags)));
CREATE INDEX sakura_os_uploads_usage ON sakura_os_uploads(bucket,weight);
CREATE TABLE sakura_os_parts(upload TEXT NOT NULL REFERENCES sakura_os_uploads(id) ON DELETE CASCADE, number INTEGER NOT NULL, etag TEXT NOT NULL, size INTEGER NOT NULL, modified TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(upload,number));
CREATE INDEX sakura_os_parts_usage ON sakura_os_parts(upload,size);
CREATE TABLE sakura_apprun_user(singleton INTEGER PRIMARY KEY CHECK(singleton=1));
CREATE TABLE sakura_apprun_applications(id TEXT PRIMARY KEY, resource_id TEXT NOT NULL UNIQUE, name TEXT NOT NULL UNIQUE, created TEXT NOT NULL, traffic TEXT NOT NULL, filter TEXT NOT NULL);
CREATE TABLE sakura_apprun_versions(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, application TEXT NOT NULL REFERENCES sakura_apprun_applications(id) ON DELETE CASCADE, name TEXT NOT NULL, created TEXT NOT NULL, configuration TEXT NOT NULL);
