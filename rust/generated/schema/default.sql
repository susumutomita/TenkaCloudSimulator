CREATE TABLE buckets(name TEXT PRIMARY KEY, region TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE objects(bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE RESTRICT, key TEXT NOT NULL, content_type TEXT NOT NULL, etag TEXT NOT NULL, modified TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(bucket,key));
CREATE TABLE identity_policies(name TEXT PRIMARY KEY, document TEXT NOT NULL);
CREATE TABLE aws_s3_config(bucket TEXT PRIMARY KEY REFERENCES buckets(name) ON DELETE CASCADE,status TEXT NOT NULL CHECK(status IN ('','Enabled','Suspended')),public_access TEXT,default_storage_class TEXT NOT NULL DEFAULT 'STANDARD' CHECK(default_storage_class IN ('STANDARD','INTELLIGENT_TIERING')),lifecycle TEXT);
CREATE TABLE aws_s3_versions(seq INTEGER PRIMARY KEY AUTOINCREMENT,bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE RESTRICT,key TEXT NOT NULL,version TEXT NOT NULL,marker INTEGER NOT NULL CHECK(marker IN (0,1)),content_type TEXT NOT NULL,etag TEXT NOT NULL,modified TEXT NOT NULL,data BLOB NOT NULL,storage_class TEXT NOT NULL DEFAULT 'STANDARD' CHECK(storage_class IN ('STANDARD','INTELLIGENT_TIERING')),attributes TEXT NOT NULL DEFAULT '{}',UNIQUE(bucket,key,version));
CREATE TABLE aws_s3_bucket_generations(bucket TEXT PRIMARY KEY REFERENCES buckets(name) ON DELETE CASCADE,generation TEXT NOT NULL UNIQUE CHECK(length(generation)=32));
CREATE TABLE aws_s3_tags(bucket TEXT PRIMARY KEY REFERENCES buckets(name) ON DELETE CASCADE,document TEXT NOT NULL);
CREATE INDEX aws_s3_version_keys ON aws_s3_versions(bucket,key,seq DESC);
CREATE TABLE aws_s3_uploads(id TEXT PRIMARY KEY,bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE RESTRICT,key TEXT NOT NULL,content_type TEXT NOT NULL,initiated TEXT NOT NULL,storage_class TEXT NOT NULL DEFAULT 'STANDARD' CHECK(storage_class IN ('STANDARD','INTELLIGENT_TIERING')),attributes TEXT NOT NULL DEFAULT '{}');
CREATE INDEX aws_s3_upload_keys ON aws_s3_uploads(bucket,key,id);
CREATE TABLE aws_s3_parts(upload TEXT NOT NULL REFERENCES aws_s3_uploads(id) ON DELETE CASCADE,number INTEGER NOT NULL CHECK(number BETWEEN 1 AND 10000),etag TEXT NOT NULL,modified TEXT NOT NULL,data BLOB NOT NULL,checksum TEXT NOT NULL DEFAULT '',PRIMARY KEY(upload,number));
CREATE TABLE aws_ssm_parameters(region TEXT NOT NULL,name TEXT NOT NULL,type TEXT NOT NULL,value TEXT NOT NULL,description TEXT NOT NULL,version INTEGER NOT NULL CHECK(version>0),modified REAL NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE aws_ssm_documents(region TEXT NOT NULL,name TEXT NOT NULL,latest INTEGER NOT NULL CHECK(latest>0),PRIMARY KEY(region,name));
CREATE TABLE aws_ssm_document_versions(region TEXT NOT NULL,name TEXT NOT NULL,version INTEGER NOT NULL CHECK(version>0),content TEXT NOT NULL,created REAL NOT NULL,PRIMARY KEY(region,name,version),FOREIGN KEY(region,name) REFERENCES aws_ssm_documents(region,name) ON DELETE CASCADE);
CREATE TABLE aws_sns_topics(region TEXT NOT NULL,name TEXT NOT NULL,arn TEXT NOT NULL UNIQUE,display_name TEXT NOT NULL DEFAULT '',fifo INTEGER NOT NULL DEFAULT 0 CHECK(fifo IN (0,1)),created REAL NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE aws_sns_notification_policies(
			generation INTEGER PRIMARY KEY AUTOINCREMENT CHECK(generation>0),
			topic_arn TEXT NOT NULL UNIQUE REFERENCES aws_sns_topics(arn) ON DELETE CASCADE,
			policy TEXT NOT NULL CHECK(length(CAST(policy AS BLOB)) BETWEEN 1 AND 8192));
CREATE TABLE aws_sns_subscriptions(arn TEXT PRIMARY KEY,topic_arn TEXT NOT NULL,protocol TEXT NOT NULL,endpoint TEXT NOT NULL,created REAL NOT NULL);
CREATE TABLE aws_sns_messages(id TEXT PRIMARY KEY,topic_arn TEXT NOT NULL,message TEXT NOT NULL,subject TEXT NOT NULL DEFAULT '',published REAL NOT NULL);
CREATE TABLE aws_sns_deliveries(message_id TEXT NOT NULL,subscription_arn TEXT NOT NULL,PRIMARY KEY(message_id,subscription_arn));
CREATE INDEX aws_sns_subscriptions_topic ON aws_sns_subscriptions(topic_arn);
CREATE INDEX aws_sns_messages_topic ON aws_sns_messages(topic_arn);
CREATE UNIQUE INDEX aws_sns_subscription_endpoint ON aws_sns_subscriptions(topic_arn,protocol,endpoint);
CREATE TABLE aws_sqs_queues(region TEXT NOT NULL,name TEXT NOT NULL,created REAL NOT NULL,visibility_timeout INTEGER NOT NULL,delay_seconds INTEGER NOT NULL,retention_seconds INTEGER NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE aws_sqs_messages(id TEXT NOT NULL,region TEXT NOT NULL,queue TEXT NOT NULL,body TEXT NOT NULL,attributes TEXT NOT NULL,sent REAL NOT NULL,visible REAL NOT NULL,receive_count INTEGER NOT NULL,receipt TEXT NOT NULL,PRIMARY KEY(region,queue,id));
CREATE TABLE aws_sqs_redrive(region TEXT NOT NULL,name TEXT NOT NULL,dead_letter_queue TEXT NOT NULL,max_receive_count INTEGER NOT NULL,PRIMARY KEY(region,name),FOREIGN KEY(region,name) REFERENCES aws_sqs_queues(region,name) ON DELETE CASCADE);
CREATE TABLE aws_kms_keys (
 region TEXT NOT NULL,key_id TEXT NOT NULL,description TEXT NOT NULL,created REAL NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('Enabled','Disabled')),
 material BLOB NOT NULL CHECK(typeof(material)='blob' AND length(material)=32),
 encryptions INTEGER NOT NULL CHECK(encryptions>=0 AND encryptions<=4294967296),policy TEXT NOT NULL,
 PRIMARY KEY(region,key_id));
CREATE TABLE aws_kms_grants (
 region TEXT NOT NULL, key_id TEXT NOT NULL, grant_id TEXT NOT NULL, role_arn TEXT NOT NULL,
 role_id TEXT NOT NULL, name TEXT NOT NULL, created REAL NOT NULL,
 PRIMARY KEY(region,key_id,grant_id), FOREIGN KEY(region,key_id) REFERENCES aws_kms_keys(region,key_id));
CREATE UNIQUE INDEX aws_kms_named_grants ON aws_kms_grants(region,key_id,role_id,name) WHERE name<>'';
CREATE TABLE aws_kms_grant_signer (singleton INTEGER PRIMARY KEY CHECK(singleton=1),secret BLOB NOT NULL CHECK(length(secret)=32));
CREATE TABLE aws_kms_pending_deletions (
 region TEXT NOT NULL, key_id TEXT NOT NULL,
 scheduled_ms INTEGER NOT NULL CHECK(typeof(scheduled_ms)='integer' AND scheduled_ms>0),
 window_days INTEGER NOT NULL CHECK(typeof(window_days)='integer' AND window_days BETWEEN 7 AND 30),
 due_ms INTEGER NOT NULL CHECK(typeof(due_ms)='integer' AND due_ms=scheduled_ms+window_days*86400000),
 PRIMARY KEY(region,key_id), FOREIGN KEY(region,key_id) REFERENCES aws_kms_keys(region,key_id));
CREATE INDEX aws_kms_deletion_deadlines ON aws_kms_pending_deletions(due_ms);
CREATE TABLE aws_secret_settings(id INTEGER PRIMARY KEY CHECK(id=1),cursor_key BLOB NOT NULL CHECK(length(cursor_key)=32));
CREATE TABLE aws_secret_arns(arn TEXT PRIMARY KEY,region TEXT NOT NULL,name TEXT NOT NULL,created INTEGER NOT NULL);
CREATE TABLE aws_secrets(region TEXT NOT NULL,arn TEXT NOT NULL,name TEXT NOT NULL,description TEXT NOT NULL,created INTEGER NOT NULL,changed INTEGER NOT NULL,PRIMARY KEY(region,arn),UNIQUE(region,name),FOREIGN KEY(arn) REFERENCES aws_secret_arns(arn));
CREATE TABLE aws_secret_versions(region TEXT NOT NULL,arn TEXT NOT NULL,version_id TEXT NOT NULL,value BLOB NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(region,arn,version_id),FOREIGN KEY(region,arn) REFERENCES aws_secrets(region,arn) ON DELETE CASCADE);
CREATE TABLE aws_secret_stages(region TEXT NOT NULL,arn TEXT NOT NULL,stage TEXT NOT NULL CHECK(stage IN ('AWSCURRENT','AWSPREVIOUS')),version_id TEXT NOT NULL,PRIMARY KEY(region,arn,stage),FOREIGN KEY(region,arn,version_id) REFERENCES aws_secret_versions(region,arn,version_id) ON DELETE CASCADE);
CREATE TRIGGER aws_secret_versions_immutable BEFORE UPDATE ON aws_secret_versions BEGIN SELECT RAISE(ABORT,'secret versions are immutable'); END;
CREATE TABLE aws_dynamodb_tables(region TEXT NOT NULL,name TEXT NOT NULL,table_id TEXT NOT NULL,schema TEXT NOT NULL,billing TEXT NOT NULL,read_units INTEGER NOT NULL,write_units INTEGER NOT NULL,created REAL NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE aws_dynamodb_items(region TEXT NOT NULL,table_name TEXT NOT NULL,pk TEXT NOT NULL,sk TEXT NOT NULL,item TEXT NOT NULL,PRIMARY KEY(region,table_name,pk,sk));
CREATE TABLE aws_simpledb_domains (account TEXT NOT NULL, region TEXT NOT NULL, name TEXT NOT NULL, PRIMARY KEY(account,region,name));
CREATE TABLE aws_simpledb_items (account TEXT NOT NULL, region TEXT NOT NULL, domain TEXT NOT NULL, name TEXT NOT NULL, attributes TEXT NOT NULL, PRIMARY KEY(account,region,domain,name), FOREIGN KEY(account,region,domain) REFERENCES aws_simpledb_domains(account,region,name) ON DELETE CASCADE);
CREATE TABLE aws_ec2_network_resources(region TEXT NOT NULL,id TEXT NOT NULL,stack_id TEXT NOT NULL,kind TEXT NOT NULL,document TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>0),PRIMARY KEY(region,id));
CREATE TABLE aws_ec2_gateway_routes(
 region TEXT NOT NULL, route_table TEXT NOT NULL, destination TEXT NOT NULL,
 vpc TEXT NOT NULL, gateway TEXT NOT NULL,
 PRIMARY KEY(region, route_table, destination));
CREATE TABLE aws_ec2_route_propagation(
 region TEXT NOT NULL, route_table TEXT NOT NULL, gateway TEXT NOT NULL,
 PRIMARY KEY(region, route_table, gateway));
CREATE TABLE aws_ec2_edge_associations(
 region TEXT NOT NULL, gateway TEXT NOT NULL, route_table TEXT NOT NULL,
 vpc TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 PRIMARY KEY(region, gateway));
CREATE TABLE aws_ec2_cidr_blocks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, id TEXT NOT NULL, vpc TEXT NOT NULL, subnet TEXT NOT NULL, block TEXT NOT NULL,
 UNIQUE(region, id), UNIQUE(region, vpc, subnet, block));
CREATE TABLE aws_ec2_vpc_dhcp_options(
 region TEXT NOT NULL, vpc TEXT NOT NULL, options TEXT NOT NULL, PRIMARY KEY(region, vpc));
CREATE TABLE aws_elb_load_balancers(arn TEXT PRIMARY KEY,region TEXT NOT NULL,name TEXT NOT NULL,document TEXT NOT NULL,UNIQUE(region,name));
CREATE TABLE aws_elb_placement_refs(
    alb TEXT NOT NULL REFERENCES aws_elb_load_balancers(arn) ON DELETE CASCADE,
    region TEXT NOT NULL, resource_id TEXT NOT NULL, PRIMARY KEY(alb,resource_id),
    FOREIGN KEY(region,resource_id) REFERENCES aws_ec2_network_resources(region,id) ON DELETE RESTRICT
 ) WITHOUT ROWID;
CREATE INDEX aws_elb_placement_by_network ON aws_elb_placement_refs(region,resource_id);
CREATE TABLE aws_ec2_endpoint_refs(
    owner TEXT NOT NULL, balancer TEXT REFERENCES aws_elb_load_balancers(arn) ON DELETE RESTRICT,
    region TEXT, resource_id TEXT, UNIQUE(owner,resource_id), CHECK((balancer IS NULL)<>(resource_id IS NULL)),
    FOREIGN KEY(region,resource_id) REFERENCES aws_ec2_network_resources(region,id) ON DELETE RESTRICT
 );
CREATE UNIQUE INDEX aws_ec2_endpoint_service_of_balancer ON aws_ec2_endpoint_refs(balancer) WHERE owner GLOB '*:vpc-endpoint-service/*';
CREATE INDEX aws_ec2_endpoint_by_network ON aws_ec2_endpoint_refs(region,resource_id);
CREATE TABLE aws_elb_target_groups(arn TEXT PRIMARY KEY,region TEXT NOT NULL,name TEXT NOT NULL,document TEXT NOT NULL,epoch INTEGER NOT NULL,checks INTEGER NOT NULL,UNIQUE(region,name));
CREATE TABLE aws_elb_listeners(arn TEXT PRIMARY KEY,region TEXT NOT NULL,load_balancer TEXT NOT NULL REFERENCES aws_elb_load_balancers(arn) ON DELETE CASCADE,port INTEGER NOT NULL,target_group TEXT REFERENCES aws_elb_target_groups(arn),document TEXT NOT NULL,UNIQUE(load_balancer,port));
CREATE TABLE aws_elb_targets(target_group TEXT PRIMARY KEY REFERENCES aws_elb_target_groups(arn) ON DELETE CASCADE,function_arn TEXT NOT NULL,epoch INTEGER NOT NULL,state TEXT NOT NULL,reason TEXT NOT NULL,description TEXT NOT NULL,successes INTEGER NOT NULL,failures INTEGER NOT NULL,due INTEGER NOT NULL);
CREATE TABLE aws_cloudfront_vpc_origins (
		id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, alb TEXT NOT NULL REFERENCES aws_elb_load_balancers(arn) ON DELETE RESTRICT,
		document TEXT NOT NULL);
CREATE TABLE aws_cloudfront_distributions (
 id TEXT PRIMARY KEY, caller TEXT NOT NULL UNIQUE, revision TEXT NOT NULL,
 bucket TEXT NOT NULL, bucket_created TEXT NOT NULL, bucket_region TEXT NOT NULL, document TEXT NOT NULL);
CREATE TABLE aws_cloudfront_invalidations (
 distribution TEXT NOT NULL REFERENCES aws_cloudfront_distributions(id) ON DELETE CASCADE,
 id TEXT NOT NULL, caller TEXT NOT NULL, document TEXT NOT NULL,
 PRIMARY KEY(distribution,id), UNIQUE(distribution,caller));
CREATE TABLE aws_cloudfront_cache (
 distribution TEXT NOT NULL REFERENCES aws_cloudfront_distributions(id) ON DELETE CASCADE,
 revision TEXT NOT NULL, principal TEXT NOT NULL, object_key TEXT NOT NULL,
 expires REAL NOT NULL, inserted REAL NOT NULL, content_type TEXT NOT NULL, etag TEXT NOT NULL, data BLOB NOT NULL,
 PRIMARY KEY(distribution,revision,principal,object_key));
CREATE TABLE aws_ec2_native_security_groups(
		region TEXT NOT NULL,
		id TEXT NOT NULL,
		vpc_id TEXT NOT NULL,
		name TEXT NOT NULL COLLATE NOCASE CHECK(length(name) BETWEEN 1 AND 255),
		PRIMARY KEY(region,id),
		UNIQUE(region,vpc_id,name),
		FOREIGN KEY(region,id) REFERENCES aws_ec2_network_resources(region,id) ON DELETE RESTRICT,
		FOREIGN KEY(region,vpc_id) REFERENCES aws_ec2_network_resources(region,id) ON DELETE RESTRICT,
		CHECK(id<>vpc_id)
	) WITHOUT ROWID;
CREATE TABLE aws_ec2_network_acl_replay(
		region TEXT NOT NULL,
		token_hash BLOB NOT NULL CHECK(length(token_hash)=32),
		request_hash BLOB NOT NULL CHECK(length(request_hash)=32),
		acl_id TEXT NOT NULL,
		PRIMARY KEY(region,token_hash)
	) WITHOUT ROWID;
CREATE TABLE aws_ec2_native_acl_defaults(
		region TEXT NOT NULL,
		vpc_id TEXT NOT NULL,
		acl_id TEXT NOT NULL,
		profile TEXT NOT NULL CHECK(profile='ipv4-default-v1'),
		PRIMARY KEY(region,vpc_id),
		UNIQUE(region,acl_id),
		FOREIGN KEY(region,vpc_id) REFERENCES aws_ec2_network_resources(region,id) ON DELETE RESTRICT
	) WITHOUT ROWID;
CREATE TABLE aws_ec2_native_acl_associations(
		region TEXT NOT NULL,
		subnet_id TEXT NOT NULL,
		vpc_id TEXT NOT NULL,
		custom_acl_id TEXT,
		association_id TEXT NOT NULL,
		previous_id TEXT,
		generation INTEGER NOT NULL CHECK(generation>0),
		CHECK((generation=1 AND previous_id IS NULL) OR
			(generation>1 AND previous_id IS NOT NULL AND previous_id<>association_id)),
		PRIMARY KEY(region,subnet_id),
		UNIQUE(region,association_id),
		UNIQUE(region,previous_id),
		FOREIGN KEY(region,vpc_id) REFERENCES aws_ec2_native_acl_defaults(region,vpc_id) ON DELETE RESTRICT,
		FOREIGN KEY(region,subnet_id) REFERENCES aws_ec2_network_resources(region,id) ON DELETE RESTRICT,
		FOREIGN KEY(region,custom_acl_id) REFERENCES aws_ec2_network_resources(region,id) ON DELETE RESTRICT
	) WITHOUT ROWID;
CREATE INDEX aws_ec2_acl_associations_vpc ON aws_ec2_native_acl_associations(region,vpc_id);
CREATE INDEX aws_ec2_acl_associations_custom ON aws_ec2_native_acl_associations(region,custom_acl_id);
CREATE TABLE aws_ec2_native_route_table_replay(
		region TEXT NOT NULL,
		token_hash BLOB NOT NULL CHECK(length(token_hash)=32),
		request_hash BLOB NOT NULL CHECK(length(request_hash)=32),
		route_table_id TEXT NOT NULL,
		PRIMARY KEY(region,token_hash),
		UNIQUE(region,route_table_id)
	) WITHOUT ROWID;
CREATE TABLE aws_ebs_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, kind TEXT NOT NULL CHECK(kind IN ('volume','snapshot')),
 region TEXT NOT NULL, token TEXT, request TEXT NOT NULL, document TEXT NOT NULL, UNIQUE(kind, region, token));
CREATE TABLE aws_ebs_blocks(
 checksum BLOB PRIMARY KEY CHECK(length(checksum)=32), data BLOB NOT NULL CHECK(length(data)=524288));
CREATE TABLE aws_ebs_block_map(
 owner TEXT NOT NULL REFERENCES aws_ebs_resources(id) ON DELETE CASCADE, block INTEGER NOT NULL CHECK(block>=0),
 checksum BLOB NOT NULL REFERENCES aws_ebs_blocks(checksum) ON DELETE RESTRICT, changed INTEGER NOT NULL,
 PRIMARY KEY(owner, block)) WITHOUT ROWID;
CREATE INDEX aws_ebs_block_map_checksum ON aws_ebs_block_map(checksum);
CREATE TABLE aws_ebs_public_access(region TEXT PRIMARY KEY, state TEXT NOT NULL);
CREATE TABLE aws_apigateway_apis (
 region TEXT NOT NULL,id TEXT NOT NULL,document TEXT NOT NULL,PRIMARY KEY(region,id));
CREATE TABLE aws_apigateway_resources (
 region TEXT NOT NULL,api_id TEXT NOT NULL,id TEXT NOT NULL,parent_id TEXT,path TEXT NOT NULL,document TEXT NOT NULL,
 PRIMARY KEY(region,api_id,id),UNIQUE(region,api_id,path),
 FOREIGN KEY(region,api_id) REFERENCES aws_apigateway_apis(region,id) ON DELETE CASCADE);
CREATE TABLE aws_apigateway_deployments (
 region TEXT NOT NULL,api_id TEXT NOT NULL,id TEXT NOT NULL,document TEXT NOT NULL,snapshot TEXT NOT NULL,
 PRIMARY KEY(region,api_id,id),FOREIGN KEY(region,api_id) REFERENCES aws_apigateway_apis(region,id) ON DELETE CASCADE);
CREATE TABLE aws_apigateway_stages (
 region TEXT NOT NULL,api_id TEXT NOT NULL,name TEXT NOT NULL,deployment_id TEXT NOT NULL,document TEXT NOT NULL,
 PRIMARY KEY(region,api_id,name),FOREIGN KEY(region,api_id,deployment_id) REFERENCES aws_apigateway_deployments(region,api_id,id));
CREATE TABLE aws_lambda_resource_policies(region TEXT NOT NULL,function_name TEXT NOT NULL,revision TEXT NOT NULL,document TEXT NOT NULL,PRIMARY KEY(region,function_name),FOREIGN KEY(region,function_name) REFERENCES aws_lambda_functions(region,name) ON DELETE CASCADE);
CREATE TABLE aws_catalog_origin(
		id INTEGER PRIMARY KEY CHECK(id=1), created_ms INTEGER NOT NULL);
CREATE TABLE aws_catalog_resources(
 service TEXT NOT NULL, region TEXT NOT NULL, kind TEXT NOT NULL, parent TEXT NOT NULL,
 id TEXT NOT NULL, name TEXT NOT NULL, arn TEXT NOT NULL, document TEXT NOT NULL,
 tags TEXT NOT NULL, seq INTEGER NOT NULL, generation INTEGER NOT NULL,
 PRIMARY KEY(service, region, kind, parent, id));
CREATE UNIQUE INDEX aws_catalog_resources_arn ON aws_catalog_resources(arn);
CREATE INDEX aws_catalog_resources_name ON aws_catalog_resources(service, region, kind, parent, name);
CREATE TABLE aws_catalog_idempotency(
 service TEXT NOT NULL, region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, arn TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(service, region, operation, token));
CREATE TABLE aws_catalog_sequence(id INTEGER PRIMARY KEY CHECK(id = 1), next INTEGER NOT NULL);
CREATE TABLE aws_ec2_prefix_list_entries(
 region TEXT NOT NULL, list TEXT NOT NULL, cidr TEXT NOT NULL, description TEXT NOT NULL,
 since INTEGER NOT NULL, until INTEGER NOT NULL,
 PRIMARY KEY(region, list, cidr, since)) WITHOUT ROWID;
CREATE INDEX aws_ec2_prefix_list_entries_until ON aws_ec2_prefix_list_entries(region, list, until);
CREATE TABLE aws_ecr_blobs(
 id INTEGER PRIMARY KEY AUTOINCREMENT, digest TEXT UNIQUE, size INTEGER NOT NULL CHECK(size >= 0),
 upload TEXT UNIQUE, repository TEXT REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, started INTEGER,
 CHECK((digest IS NULL) = (upload IS NOT NULL)), CHECK((upload IS NULL) = (repository IS NULL)));
CREATE TABLE aws_ecr_parts(
 blob INTEGER NOT NULL REFERENCES aws_ecr_blobs(id) ON DELETE CASCADE, start INTEGER NOT NULL, data BLOB NOT NULL,
 PRIMARY KEY(blob, start)) WITHOUT ROWID;
CREATE TABLE aws_ecr_layers(
 repository TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 blob INTEGER NOT NULL REFERENCES aws_ecr_blobs(id), PRIMARY KEY(repository, blob)) WITHOUT ROWID;
CREATE INDEX aws_ecr_layers_blob ON aws_ecr_layers(blob);
CREATE TRIGGER aws_ecr_last_link AFTER DELETE ON aws_ecr_layers
 WHEN NOT EXISTS(SELECT 1 FROM aws_ecr_layers WHERE blob=OLD.blob)
 BEGIN DELETE FROM aws_ecr_blobs WHERE id=OLD.blob; END;
CREATE TABLE aws_ecr_manifests(
 digest TEXT PRIMARY KEY, manifest BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE aws_ecr_images(
 id INTEGER PRIMARY KEY AUTOINCREMENT, repository TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 digest TEXT NOT NULL REFERENCES aws_ecr_manifests(digest), media TEXT NOT NULL, artifact TEXT NOT NULL, pushed INTEGER NOT NULL,
 UNIQUE(repository, digest));
CREATE INDEX aws_ecr_images_digest ON aws_ecr_images(digest);
CREATE TRIGGER aws_ecr_last_image AFTER DELETE ON aws_ecr_images
 WHEN NOT EXISTS(SELECT 1 FROM aws_ecr_images WHERE digest=OLD.digest)
 BEGIN DELETE FROM aws_ecr_manifests WHERE digest=OLD.digest; END;
CREATE TABLE aws_ecr_image_layers(
 image INTEGER NOT NULL REFERENCES aws_ecr_images(id) ON DELETE CASCADE,
 repository TEXT NOT NULL, blob INTEGER NOT NULL, PRIMARY KEY(image, blob),
 FOREIGN KEY(repository, blob) REFERENCES aws_ecr_layers(repository, blob)) WITHOUT ROWID;
CREATE INDEX aws_ecr_image_layers_blob ON aws_ecr_image_layers(repository, blob);
CREATE TABLE aws_ecr_tags(
 repository TEXT NOT NULL, tag TEXT NOT NULL, digest TEXT NOT NULL, PRIMARY KEY(repository, tag),
 FOREIGN KEY(repository, digest) REFERENCES aws_ecr_images(repository, digest) ON DELETE CASCADE) WITHOUT ROWID;
CREATE TABLE aws_iam_roles (
 name TEXT PRIMARY KEY COLLATE NOCASE, role_id TEXT NOT NULL, trust TEXT NOT NULL,
 created TEXT NOT NULL, description TEXT NOT NULL, duration INTEGER NOT NULL,
 deleted INTEGER NOT NULL CHECK(deleted IN(0,1)));
CREATE TABLE aws_iam_role_policies (
 role_name TEXT NOT NULL REFERENCES aws_iam_roles(name), name TEXT NOT NULL,
 document TEXT NOT NULL, PRIMARY KEY(role_name,name));
CREATE UNIQUE INDEX aws_iam_role_generation ON aws_iam_roles(name,role_id);
CREATE TABLE aws_iam_managed_policies (
 name TEXT PRIMARY KEY COLLATE NOCASE, policy_id TEXT NOT NULL, path TEXT NOT NULL,
 description TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL,
 default_version INTEGER NOT NULL, next_version INTEGER NOT NULL, deleted INTEGER NOT NULL CHECK(deleted IN(0,1)),
 UNIQUE(name,policy_id));
CREATE TABLE aws_iam_managed_policy_versions (
 policy_name TEXT NOT NULL COLLATE NOCASE, policy_id TEXT NOT NULL, version_number INTEGER NOT NULL CHECK(version_number>0),
 document TEXT NOT NULL, created TEXT NOT NULL, PRIMARY KEY(policy_name,policy_id,version_number),
 FOREIGN KEY(policy_name,policy_id) REFERENCES aws_iam_managed_policies(name,policy_id));
CREATE TABLE aws_iam_role_managed_policies (
 role_name TEXT NOT NULL COLLATE NOCASE, role_id TEXT NOT NULL, policy_name TEXT NOT NULL COLLATE NOCASE, policy_id TEXT NOT NULL,
 PRIMARY KEY(role_name,policy_name),
 FOREIGN KEY(role_name,role_id) REFERENCES aws_iam_roles(name,role_id),
 FOREIGN KEY(policy_name,policy_id) REFERENCES aws_iam_managed_policies(name,policy_id));
CREATE TABLE aws_iam_role_boundaries (
 role_name TEXT PRIMARY KEY COLLATE NOCASE, role_id TEXT NOT NULL,
 policy_name TEXT NOT NULL COLLATE NOCASE, policy_id TEXT NOT NULL,
 FOREIGN KEY(role_name,role_id) REFERENCES aws_iam_roles(name,role_id),
 FOREIGN KEY(policy_name,policy_id) REFERENCES aws_iam_managed_policies(name,policy_id));
CREATE TABLE aws_iam_instance_profiles (
 name TEXT PRIMARY KEY COLLATE NOCASE, profile_id TEXT NOT NULL,
 created TEXT NOT NULL, deleted INTEGER NOT NULL CHECK(deleted IN(0,1)),
 UNIQUE(name,profile_id));
CREATE TABLE aws_iam_instance_profile_roles (
 profile_name TEXT PRIMARY KEY COLLATE NOCASE, profile_id TEXT NOT NULL,
 role_name TEXT NOT NULL COLLATE NOCASE, role_id TEXT NOT NULL,
 FOREIGN KEY(profile_name,profile_id) REFERENCES aws_iam_instance_profiles(name,profile_id),
 FOREIGN KEY(role_name,role_id) REFERENCES aws_iam_roles(name,role_id));
CREATE TABLE aws_cfn_stacks(region TEXT NOT NULL,name TEXT NOT NULL,id TEXT NOT NULL UNIQUE,document TEXT NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE aws_cfn_ownership(namespace TEXT NOT NULL,kind TEXT NOT NULL,physical_id TEXT NOT NULL,stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id) ON DELETE RESTRICT,PRIMARY KEY(namespace,kind,physical_id));
CREATE TABLE aws_cfn_custom_buckets(
		stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id) ON DELETE CASCADE,
		bucket TEXT NOT NULL, generation TEXT NOT NULL,
		PRIMARY KEY(stack_id,bucket));
CREATE TABLE aws_cfn_custom_versions(
		seq INTEGER PRIMARY KEY REFERENCES aws_s3_versions(seq) ON DELETE CASCADE,
		stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id) ON DELETE RESTRICT,
		logical_id TEXT NOT NULL, request_id TEXT NOT NULL,
		confirmed INTEGER NOT NULL DEFAULT 0 CHECK(confirmed IN (0,1)));
CREATE INDEX aws_cfn_custom_write ON aws_cfn_custom_versions(stack_id,logical_id,request_id);
CREATE TABLE aws_wafv2_acls(region TEXT NOT NULL,id TEXT NOT NULL,name TEXT NOT NULL,document TEXT NOT NULL,lock_token TEXT NOT NULL,PRIMARY KEY(region,id),UNIQUE(region,name));
CREATE TABLE aws_wafv2_tags(region TEXT NOT NULL,acl_id TEXT NOT NULL,key TEXT NOT NULL,value TEXT NOT NULL,PRIMARY KEY(region,acl_id,key),FOREIGN KEY(region,acl_id) REFERENCES aws_wafv2_acls(region,id) ON DELETE CASCADE);
CREATE TABLE aws_wafv2_associations(region TEXT NOT NULL,resource_arn TEXT NOT NULL,acl_id TEXT NOT NULL,api_id TEXT NOT NULL,stage_name TEXT NOT NULL,PRIMARY KEY(region,resource_arn),FOREIGN KEY(region,acl_id) REFERENCES aws_wafv2_acls(region,id),FOREIGN KEY(region,api_id,stage_name) REFERENCES aws_apigateway_stages(region,api_id,name) ON DELETE RESTRICT);
CREATE TABLE aws_wafv2_balancer_associations(region TEXT NOT NULL,resource_arn TEXT NOT NULL REFERENCES aws_elb_load_balancers(arn) ON DELETE CASCADE,acl_id TEXT NOT NULL,PRIMARY KEY(region,resource_arn),FOREIGN KEY(region,acl_id) REFERENCES aws_wafv2_acls(region,id));
CREATE TABLE aws_wafv2_rates(region TEXT NOT NULL,acl_id TEXT NOT NULL,rule TEXT NOT NULL,address TEXT NOT NULL,slot INTEGER NOT NULL,requests INTEGER NOT NULL,PRIMARY KEY(region,acl_id,rule,address,slot),FOREIGN KEY(region,acl_id) REFERENCES aws_wafv2_acls(region,id) ON DELETE CASCADE) WITHOUT ROWID;
CREATE INDEX aws_wafv2_rates_by_slot ON aws_wafv2_rates(slot,region,acl_id,rule);
CREATE TABLE aws_cfn_waf_bindings (
			region TEXT NOT NULL, resource_arn TEXT NOT NULL, stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id),
			PRIMARY KEY(region, resource_arn),
			FOREIGN KEY(region, resource_arn) REFERENCES aws_wafv2_associations(region, resource_arn) ON DELETE CASCADE
		);
CREATE TRIGGER aws_cfn_waf_reassigned AFTER UPDATE OF acl_id ON aws_wafv2_associations
		WHEN OLD.acl_id <> NEW.acl_id BEGIN
			DELETE FROM aws_cfn_waf_bindings WHERE region=OLD.region AND resource_arn=OLD.resource_arn;
		END;
CREATE TABLE aws_cfn_waf_balancer_bindings (
			region TEXT NOT NULL, resource_arn TEXT NOT NULL, stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id),
			PRIMARY KEY(region, resource_arn),
			FOREIGN KEY(region, resource_arn) REFERENCES aws_wafv2_balancer_associations(region, resource_arn) ON DELETE CASCADE
		);
CREATE TRIGGER aws_cfn_waf_balancer_reassigned AFTER UPDATE OF acl_id ON aws_wafv2_balancer_associations
		WHEN OLD.acl_id <> NEW.acl_id BEGIN
			DELETE FROM aws_cfn_waf_balancer_bindings WHERE region=OLD.region AND resource_arn=OLD.resource_arn;
		END;
CREATE TABLE aws_cfn_event_history(
 stack_id TEXT PRIMARY KEY, region TEXT NOT NULL, stack_name TEXT NOT NULL,
 deleted INTEGER NOT NULL DEFAULT 0, last_sequence INTEGER NOT NULL DEFAULT 0);
CREATE TABLE aws_cfn_events(
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 event_id TEXT NOT NULL UNIQUE, stack_id TEXT NOT NULL REFERENCES aws_cfn_event_history(stack_id) ON DELETE CASCADE,
 logical_id TEXT NOT NULL, physical_id TEXT NOT NULL, resource_type TEXT NOT NULL,
 timestamp TEXT NOT NULL, status TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '');
CREATE INDEX aws_cfn_events_stack ON aws_cfn_events(stack_id,sequence);
CREATE TABLE aws_cfn_delete_tokens(
 stack_id TEXT NOT NULL REFERENCES aws_cfn_event_history(stack_id) ON DELETE CASCADE, token TEXT NOT NULL,
 PRIMARY KEY(stack_id,token));
CREATE TABLE aws_cfn_custom_callbacks(
		stack_id TEXT NOT NULL, request_id TEXT NOT NULL, invocation_id TEXT NOT NULL,
		request_type TEXT NOT NULL, logical_id TEXT NOT NULL, physical_id TEXT NOT NULL,
		deadline INTEGER NOT NULL, nonce_hash BLOB NOT NULL, state TEXT NOT NULL, response BLOB,
		PRIMARY KEY(stack_id, request_id)
	);
CREATE TABLE aws_lambda_functions(region TEXT NOT NULL,name TEXT NOT NULL,document TEXT NOT NULL,code_bytes INTEGER NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE aws_lambda_urls(id TEXT NOT NULL PRIMARY KEY,region TEXT NOT NULL,function_name TEXT NOT NULL,created TEXT NOT NULL,UNIQUE(region,function_name),FOREIGN KEY(region,function_name) REFERENCES aws_lambda_functions(region,name) ON DELETE CASCADE);
CREATE TABLE aws_iam_users (
			name TEXT PRIMARY KEY COLLATE NOCASE,
			user_id TEXT NOT NULL UNIQUE,
			created TEXT NOT NULL);
CREATE TABLE aws_iam_access_keys (
			key_id TEXT PRIMARY KEY,
			user_name TEXT NOT NULL COLLATE NOCASE REFERENCES aws_iam_users(name),
			status TEXT NOT NULL CHECK(status IN ('Active','Inactive')),
			created TEXT NOT NULL);
CREATE INDEX aws_iam_access_keys_by_user
			ON aws_iam_access_keys(user_name,key_id);
CREATE TABLE aws_cloudwatch_samples(
		id INTEGER PRIMARY KEY, region TEXT NOT NULL, namespace TEXT NOT NULL, metric TEXT NOT NULL,
		dimensions TEXT NOT NULL, unit TEXT NOT NULL, at_ns INTEGER NOT NULL, value REAL NOT NULL);
CREATE INDEX aws_cloudwatch_samples_identity ON aws_cloudwatch_samples(region,namespace,metric,dimensions,at_ns);
CREATE INDEX aws_cloudwatch_samples_age ON aws_cloudwatch_samples(region,namespace,at_ns);
CREATE TABLE aws_cloudwatch_alarms(region TEXT NOT NULL,name TEXT NOT NULL,generation TEXT NOT NULL,document TEXT NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE aws_cloudwatch_alarm_settings(id INTEGER PRIMARY KEY CHECK(id=1),secret TEXT NOT NULL);
CREATE TABLE aws_logs_settings(id INTEGER PRIMARY KEY CHECK(id=1),secret BLOB NOT NULL CHECK(length(secret)=32));
CREATE TABLE aws_logs_groups(region TEXT NOT NULL,name TEXT NOT NULL,generation TEXT NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE aws_logs_streams(region TEXT NOT NULL,group_name TEXT NOT NULL,name TEXT NOT NULL,generation TEXT NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(region,group_name,name),FOREIGN KEY(region,group_name) REFERENCES aws_logs_groups(region,name) ON DELETE CASCADE);
CREATE TABLE aws_logs_events(id INTEGER PRIMARY KEY AUTOINCREMENT,region TEXT NOT NULL,group_name TEXT NOT NULL,stream_name TEXT NOT NULL,timestamp INTEGER NOT NULL,ingested INTEGER NOT NULL,message TEXT NOT NULL,FOREIGN KEY(region,group_name,stream_name) REFERENCES aws_logs_streams(region,group_name,name) ON DELETE CASCADE);
CREATE TABLE aws_logs_retention(region TEXT NOT NULL,name TEXT NOT NULL,days INTEGER NOT NULL CHECK(days>0),PRIMARY KEY(region,name),FOREIGN KEY(region,name) REFERENCES aws_logs_groups(region,name) ON DELETE CASCADE);
CREATE TABLE aws_logs_function_streams(id INTEGER PRIMARY KEY AUTOINCREMENT,region TEXT NOT NULL,group_name TEXT NOT NULL,name TEXT NOT NULL,UNIQUE(region,group_name,name),FOREIGN KEY(region,group_name,name) REFERENCES aws_logs_streams(region,group_name,name) ON DELETE CASCADE);
CREATE TABLE aws_logs_function_events(id INTEGER PRIMARY KEY REFERENCES aws_logs_events(id) ON DELETE CASCADE);
CREATE INDEX aws_logs_event_order ON aws_logs_events(region,group_name,stream_name,timestamp,id);
CREATE TABLE aws_support_cases (
  display_id INTEGER PRIMARY KEY AUTOINCREMENT,
  case_id TEXT NOT NULL UNIQUE, subject TEXT NOT NULL, created_us INTEGER NOT NULL,
  status TEXT NOT NULL CHECK(status IN ('opened','resolved')),
  language TEXT NOT NULL, issue_type TEXT NOT NULL
);
CREATE TABLE aws_support_case_services (
  case_id TEXT PRIMARY KEY NOT NULL REFERENCES aws_support_cases(case_id) ON DELETE CASCADE,
  service_code TEXT NOT NULL CHECK(service_code = 'sentinel-report-incident')
);
CREATE TABLE aws_support_communications (
  sequence INTEGER PRIMARY KEY AUTOINCREMENT,
  case_id TEXT NOT NULL REFERENCES aws_support_cases(case_id) ON DELETE CASCADE,
  created_us INTEGER NOT NULL, author TEXT NOT NULL, body TEXT NOT NULL
);
CREATE INDEX aws_support_case_communications
  ON aws_support_communications(case_id, sequence DESC);
CREATE TABLE aws_support_attachment_sets (
  set_id TEXT PRIMARY KEY, expires_us INTEGER NOT NULL
);
CREATE TABLE aws_support_staged_files (
  set_id TEXT NOT NULL REFERENCES aws_support_attachment_sets(set_id) ON DELETE CASCADE,
  position INTEGER NOT NULL, name TEXT NOT NULL, data BLOB NOT NULL,
  PRIMARY KEY(set_id, position)
);
CREATE TABLE aws_support_attachments (
  attachment_id TEXT PRIMARY KEY, sequence INTEGER NOT NULL
    REFERENCES aws_support_communications(sequence) ON DELETE CASCADE,
  position INTEGER NOT NULL, name TEXT NOT NULL, data BLOB NOT NULL,
  UNIQUE(sequence, position)
);
CREATE TABLE aws_cc_import (singleton INTEGER PRIMARY KEY CHECK(singleton=1), digest BLOB NOT NULL);
CREATE TABLE aws_cc_spaces (
 name TEXT PRIMARY KEY, region TEXT NOT NULL, display TEXT NOT NULL, description TEXT NOT NULL, cursor TEXT UNIQUE NOT NULL
);
CREATE TABLE aws_cc_projects (
 space TEXT NOT NULL REFERENCES aws_cc_spaces(name) ON DELETE RESTRICT, name TEXT NOT NULL,
 display TEXT NOT NULL, description TEXT NOT NULL, cursor TEXT UNIQUE NOT NULL, PRIMARY KEY(space,name)
);
CREATE TABLE aws_cc_workflows (
 space TEXT NOT NULL, project TEXT NOT NULL, id TEXT NOT NULL, data TEXT NOT NULL, cursor TEXT UNIQUE NOT NULL,
 PRIMARY KEY(space,project,id), FOREIGN KEY(space,project) REFERENCES aws_cc_projects(space,name) ON DELETE CASCADE
);
CREATE TABLE aws_claude_workspaces (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, region TEXT NOT NULL,
 name TEXT NOT NULL, color TEXT NOT NULL, compartment TEXT NOT NULL, tags TEXT NOT NULL,
 created_ms INTEGER NOT NULL, archived_ms INTEGER
);
CREATE TABLE aws_claude_files (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, workspace TEXT NOT NULL,
 filename TEXT NOT NULL, mime TEXT NOT NULL, size INTEGER NOT NULL, content BLOB,
 created_ms INTEGER NOT NULL, expires_ms INTEGER
);
CREATE INDEX aws_claude_files_workspace ON aws_claude_files(workspace, seq);
CREATE INDEX aws_claude_files_expiry ON aws_claude_files(expires_ms) WHERE expires_ms IS NOT NULL;
CREATE TABLE aws_route53_zones(id TEXT PRIMARY KEY,name TEXT NOT NULL,reference TEXT NOT NULL UNIQUE,comment TEXT NOT NULL);
CREATE TABLE aws_route53_records(zone TEXT NOT NULL REFERENCES aws_route53_zones(id) ON DELETE CASCADE,name TEXT NOT NULL,type TEXT NOT NULL,document TEXT NOT NULL,PRIMARY KEY(zone,name,type));
CREATE TABLE aws_route53_changes(id TEXT PRIMARY KEY,document TEXT NOT NULL);
CREATE TABLE aws_app_scaling_targets(
 region TEXT NOT NULL, resource TEXT NOT NULL, dimension TEXT NOT NULL, uid TEXT NOT NULL UNIQUE,
 table_id TEXT NOT NULL,min_cap INTEGER NOT NULL CHECK(min_cap>=1),max_cap INTEGER NOT NULL CHECK(max_cap BETWEEN min_cap AND 40000),
 created_ms INTEGER NOT NULL,PRIMARY KEY(region,resource,dimension));
CREATE TABLE aws_autoscaling_plans(region TEXT NOT NULL,name TEXT NOT NULL,source_key TEXT NOT NULL,source TEXT NOT NULL,created INTEGER NOT NULL,status_start INTEGER NOT NULL,generation TEXT NOT NULL,PRIMARY KEY(region,name),UNIQUE(region,source_key));
CREATE TABLE aws_autoscaling_plan_resources(region TEXT NOT NULL,plan TEXT NOT NULL,ordinal INTEGER NOT NULL,namespace TEXT NOT NULL,resource_id TEXT NOT NULL,dimension TEXT NOT NULL,instruction TEXT NOT NULL,table_id TEXT NOT NULL,PRIMARY KEY(region,plan,ordinal),UNIQUE(region,namespace,resource_id,dimension),FOREIGN KEY(region,plan) REFERENCES aws_autoscaling_plans(region,name) ON DELETE CASCADE);
CREATE TABLE aws_cloudcontrol_requests(
		seq INTEGER PRIMARY KEY AUTOINCREMENT, token TEXT NOT NULL UNIQUE,
		region TEXT NOT NULL, principal TEXT NOT NULL, operation TEXT NOT NULL,
		identifier TEXT NOT NULL, document TEXT NOT NULL, client TEXT, fingerprint TEXT NOT NULL,
		submitted INTEGER NOT NULL, modified INTEGER NOT NULL, status TEXT NOT NULL,
		error_code TEXT NOT NULL DEFAULT '', UNIQUE(region,principal,client));
CREATE INDEX aws_cloudcontrol_pending ON aws_cloudcontrol_requests(status, seq);
CREATE TABLE aws_org_accounts (
 id TEXT PRIMARY KEY, generation TEXT NOT NULL UNIQUE, email TEXT UNIQUE COLLATE NOCASE, name TEXT, created INTEGER NOT NULL);
CREATE TABLE aws_org_directory (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), id TEXT UNIQUE NOT NULL, root TEXT NOT NULL UNIQUE, management TEXT NOT NULL REFERENCES aws_org_accounts(id));
CREATE TABLE aws_org_units (
 id TEXT PRIMARY KEY, org TEXT NOT NULL REFERENCES aws_org_directory(id) ON DELETE CASCADE, parent TEXT NOT NULL, name TEXT NOT NULL,
 UNIQUE(org,parent,name));
CREATE TABLE aws_org_members (
 account TEXT PRIMARY KEY REFERENCES aws_org_accounts(id), org TEXT NOT NULL REFERENCES aws_org_directory(id) ON DELETE CASCADE,
 parent TEXT NOT NULL, joined INTEGER NOT NULL, changed INTEGER NOT NULL);
CREATE TABLE aws_org_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, org TEXT NOT NULL, root TEXT NOT NULL, management TEXT NOT NULL,
 account TEXT NOT NULL REFERENCES aws_org_accounts(id), parent TEXT NOT NULL, event TEXT NOT NULL, at INTEGER NOT NULL);
CREATE INDEX aws_org_event_account ON aws_org_events(account,seq);
CREATE INDEX aws_org_event_time ON aws_org_events(at);
CREATE TABLE aws_org_policies (
 id TEXT PRIMARY KEY, org TEXT NOT NULL REFERENCES aws_org_directory(id) ON DELETE CASCADE, name TEXT NOT NULL, description TEXT NOT NULL, content TEXT NOT NULL,
 managed INTEGER NOT NULL, UNIQUE(org,name));
CREATE TABLE aws_org_attached (
 policy TEXT NOT NULL REFERENCES aws_org_policies(id) ON DELETE CASCADE, target TEXT NOT NULL, PRIMARY KEY(policy,target));
CREATE TABLE aws_org_requests (
 id TEXT PRIMARY KEY, org TEXT NOT NULL REFERENCES aws_org_directory(id) ON DELETE CASCADE, name TEXT NOT NULL, email TEXT NOT NULL COLLATE NOCASE,
 requested INTEGER NOT NULL, completed INTEGER, account TEXT REFERENCES aws_org_accounts(id), failure TEXT);
CREATE TABLE aws_org_principals(principal TEXT PRIMARY KEY, email TEXT NOT NULL UNIQUE COLLATE NOCASE);
CREATE TABLE aws_org_key(id INTEGER PRIMARY KEY CHECK(id=1), secret BLOB NOT NULL CHECK(length(secret)=32));
CREATE TABLE aws_app_scaling_policies(target_uid TEXT PRIMARY KEY REFERENCES aws_app_scaling_targets(uid) ON DELETE CASCADE,
 name TEXT NOT NULL,uid TEXT NOT NULL UNIQUE,config TEXT NOT NULL,created_ms INTEGER NOT NULL,updated_ms INTEGER NOT NULL,last_minute INTEGER NOT NULL DEFAULT 0,last_change_ms INTEGER NOT NULL DEFAULT 0);
CREATE TABLE aws_app_scaling_schedules(target_uid TEXT NOT NULL REFERENCES aws_app_scaling_targets(uid) ON DELETE CASCADE,name TEXT NOT NULL,uid TEXT NOT NULL UNIQUE,
 at_ms INTEGER NOT NULL,min_cap INTEGER,max_cap INTEGER,created_ms INTEGER NOT NULL,executed INTEGER NOT NULL DEFAULT 0 CHECK(executed IN(0,1)),PRIMARY KEY(target_uid,name));
CREATE INDEX aws_app_scaling_due ON aws_app_scaling_schedules(executed,at_ms);
CREATE TABLE aws_app_scaling_activities(seq INTEGER PRIMARY KEY AUTOINCREMENT,uid TEXT UNIQUE NOT NULL,region TEXT NOT NULL,resource TEXT NOT NULL,dimension TEXT NOT NULL,
 cause TEXT NOT NULL,description TEXT NOT NULL,at_ms INTEGER NOT NULL,status TEXT NOT NULL DEFAULT 'Successful' CHECK(status IN ('Successful','Failed')));
CREATE TABLE aws_app_scaling_settings(id INTEGER PRIMARY KEY CHECK(id=1),page_key BLOB NOT NULL CHECK(length(page_key)=32));
CREATE TABLE aws_notification_rules (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT UNIQUE NOT NULL,
 region TEXT NOT NULL, name TEXT NOT NULL, owner TEXT NOT NULL, source TEXT NOT NULL
 REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, repository_id TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, generation INTEGER NOT NULL,
 enabled INTEGER NOT NULL, events TEXT NOT NULL, token TEXT, fingerprint TEXT NOT NULL,
 UNIQUE(region,name), UNIQUE(region,owner,token)
);
CREATE TABLE aws_notification_owners (
 rule_arn TEXT PRIMARY KEY REFERENCES aws_notification_rules(arn) ON DELETE CASCADE,
 principal TEXT NOT NULL REFERENCES identity_policies(name) ON DELETE CASCADE
);
CREATE TABLE aws_notification_targets (
 rule_arn TEXT NOT NULL REFERENCES aws_notification_rules(arn) ON DELETE CASCADE,
 topic_arn TEXT NOT NULL REFERENCES aws_sns_topics(arn) ON DELETE CASCADE,
 generation INTEGER NOT NULL, PRIMARY KEY(rule_arn,topic_arn)
);
CREATE TABLE aws_notification_queue_instances (
 generation INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, queue TEXT NOT NULL,
 UNIQUE(region,queue), FOREIGN KEY(region,queue) REFERENCES aws_sqs_queues(region,name) ON DELETE CASCADE
);
CREATE TABLE aws_notification_subscriptions (
 subscription_arn TEXT PRIMARY KEY REFERENCES aws_sns_subscriptions(arn) ON DELETE CASCADE,
 queue_generation INTEGER NOT NULL
);
CREATE TABLE aws_notification_outbox (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, rule_arn TEXT NOT NULL, rule_generation INTEGER NOT NULL,
 topic_arn TEXT NOT NULL, topic_generation INTEGER NOT NULL, event_id TEXT NOT NULL,
 envelope TEXT NOT NULL, topology TEXT NOT NULL, retry_ms INTEGER NOT NULL DEFAULT 0,
 UNIQUE(rule_arn,topic_arn,event_id),
 FOREIGN KEY(rule_arn,topic_arn) REFERENCES aws_notification_targets(rule_arn,topic_arn) ON DELETE CASCADE
);
CREATE INDEX aws_notification_outbox_ready ON aws_notification_outbox(retry_ms,seq);
CREATE TABLE aws_notification_deliveries (
 rule_arn TEXT NOT NULL, topic_arn TEXT NOT NULL, event_id TEXT NOT NULL,
 message_id TEXT NOT NULL UNIQUE REFERENCES aws_sns_messages(id) ON DELETE CASCADE,
 PRIMARY KEY(rule_arn,topic_arn,event_id)
);
CREATE TABLE aws_account_profile(
		account_id TEXT PRIMARY KEY, name TEXT NOT NULL,
		created_ms INTEGER, contact TEXT);
CREATE TABLE aws_catalog_ports(target TEXT PRIMARY KEY, port INTEGER NOT NULL);
CREATE TABLE aws_catalog_redis(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, db INTEGER NOT NULL, key BLOB NOT NULL,
 kind TEXT NOT NULL, value BLOB NOT NULL, expires_ms INTEGER, size INTEGER NOT NULL,
 UNIQUE(owner, db, key));
CREATE INDEX aws_catalog_redis_size ON aws_catalog_redis(owner, size);
CREATE INDEX aws_catalog_redis_expiry ON aws_catalog_redis(expires_ms) WHERE expires_ms IS NOT NULL;
CREATE TRIGGER aws_catalog_redis_owner AFTER DELETE ON aws_catalog_resources WHEN OLD.service IN ('elasticache','memorydb')
BEGIN DELETE FROM aws_catalog_redis WHERE owner=OLD.seq; END;
CREATE TABLE aws_docdb_collections(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, db TEXT NOT NULL, name TEXT NOT NULL, UNIQUE(owner, db, name));
CREATE TABLE aws_docdb_indexes(
 id INTEGER PRIMARY KEY AUTOINCREMENT, collection INTEGER NOT NULL, name TEXT NOT NULL, spec BLOB NOT NULL, UNIQUE(collection, name));
CREATE TABLE aws_docdb_documents(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, collection INTEGER NOT NULL, key BLOB NOT NULL, size INTEGER NOT NULL, document BLOB NOT NULL,
 UNIQUE(collection, key));
CREATE INDEX aws_docdb_documents_size ON aws_docdb_documents(owner, size);
CREATE TABLE aws_docdb_keys(
 idx INTEGER NOT NULL, key BLOB NOT NULL, document INTEGER NOT NULL, PRIMARY KEY(idx, key)) WITHOUT ROWID;
CREATE INDEX aws_docdb_keys_document ON aws_docdb_keys(document);
CREATE TABLE aws_docdb_writes(
 owner INTEGER NOT NULL, session BLOB NOT NULL, number INTEGER NOT NULL, at_ms INTEGER NOT NULL, reply BLOB NOT NULL, PRIMARY KEY(owner, session));
CREATE TRIGGER aws_docdb_cluster_removed AFTER DELETE ON aws_catalog_resources WHEN OLD.service='rds' AND OLD.kind='dbCluster'
BEGIN DELETE FROM aws_docdb_collections WHERE owner=OLD.seq; DELETE FROM aws_docdb_writes WHERE owner=OLD.seq; END;
CREATE TRIGGER aws_docdb_snapshot_removed AFTER DELETE ON aws_catalog_resources WHEN OLD.service='rds' AND OLD.kind='dbClusterSnapshot'
BEGIN DELETE FROM aws_docdb_collections WHERE owner=-OLD.seq; END;
CREATE TRIGGER aws_docdb_collection_removed AFTER DELETE ON aws_docdb_collections
BEGIN DELETE FROM aws_docdb_indexes WHERE collection=OLD.id; DELETE FROM aws_docdb_documents WHERE collection=OLD.id; END;
CREATE TRIGGER aws_docdb_index_removed AFTER DELETE ON aws_docdb_indexes
BEGIN DELETE FROM aws_docdb_keys WHERE idx=OLD.id; END;
CREATE TRIGGER aws_docdb_document_removed AFTER DELETE ON aws_docdb_documents
BEGIN DELETE FROM aws_docdb_keys WHERE document=OLD.id; END;
CREATE TABLE aws_athena_executions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 workgroup TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, workgroup_name TEXT NOT NULL,
 query TEXT NOT NULL, context TEXT NOT NULL, reuse TEXT NOT NULL, token TEXT, fingerprint TEXT NOT NULL,
 submitted_ms INTEGER NOT NULL, cancelled_ms INTEGER, failure TEXT NOT NULL, columns TEXT NOT NULL, result TEXT);
CREATE UNIQUE INDEX aws_athena_executions_token ON aws_athena_executions(region, token) WHERE token IS NOT NULL;
CREATE INDEX aws_athena_executions_workgroup ON aws_athena_executions(workgroup, seq);
CREATE TABLE aws_dx_assets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id)=32),
 revision TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 name TEXT NOT NULL CHECK(length(name)>0),
 size INTEGER NOT NULL CHECK(size BETWEEN 0 AND 1048576),
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 data BLOB NOT NULL CHECK(length(data)=size));
CREATE INDEX aws_dx_assets_revision ON aws_dx_assets(revision,name,seq);
CREATE TABLE aws_dx_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id)=32),
 region TEXT NOT NULL,
 revision TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 dataset TEXT NOT NULL, revid TEXT NOT NULL,
 type TEXT NOT NULL CHECK(type IN ('IMPORT_ASSETS_FROM_S3','EXPORT_ASSETS_TO_S3')),
 state TEXT NOT NULL CHECK(state IN ('WAITING','IN_PROGRESS','ERROR','COMPLETED','CANCELLED','TIMED_OUT')),
 details TEXT NOT NULL, errors TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL);
CREATE INDEX aws_dx_jobs_revision ON aws_dx_jobs(revision,seq);
CREATE INDEX aws_dx_jobs_region ON aws_dx_jobs(region,seq);
CREATE TABLE aws_er_records(
	workflow TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	source TEXT NOT NULL, unique_id TEXT NOT NULL, seq INTEGER NOT NULL,
	attrs TEXT NOT NULL, match_id TEXT NOT NULL, match_rule TEXT NOT NULL,
	PRIMARY KEY(workflow, source, unique_id));
CREATE INDEX aws_er_by_match ON aws_er_records(workflow, match_id);
CREATE TABLE aws_er_jobs(
	job_id TEXT PRIMARY KEY,
	workflow TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	seq INTEGER NOT NULL, document TEXT NOT NULL);
CREATE INDEX aws_er_jobs_by_workflow ON aws_er_jobs(workflow, seq);
CREATE TABLE glue_job_runs(
 run_id TEXT PRIMARY KEY, region TEXT NOT NULL, job_arn TEXT NOT NULL, job_seq INTEGER NOT NULL,
 seq INTEGER NOT NULL UNIQUE, started_ms INTEGER NOT NULL, document TEXT NOT NULL);
CREATE INDEX glue_job_runs_job ON glue_job_runs(job_arn, job_seq, seq);
CREATE TRIGGER glue_job_runs_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='glue' AND OLD.kind='job'
 BEGIN DELETE FROM glue_job_runs WHERE job_arn=OLD.arn AND job_seq=OLD.seq; END;
CREATE TABLE aws_fis_faults(
 experiment INTEGER NOT NULL, action TEXT NOT NULL, stream INTEGER NOT NULL,
 starts INTEGER NOT NULL, ends INTEGER NOT NULL CHECK(ends>starts),
 PRIMARY KEY(experiment, action, stream)) WITHOUT ROWID;
CREATE INDEX aws_fis_fault_stream ON aws_fis_faults(stream, starts, ends);
CREATE TABLE aws_fis_experiments(
 seq INTEGER PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, template TEXT NOT NULL, ends INTEGER NOT NULL);
CREATE INDEX aws_fis_experiment_ends ON aws_fis_experiments(region, ends);
CREATE INDEX aws_fis_experiment_template ON aws_fis_experiments(region, template, seq);
CREATE TRIGGER aws_fis_delete_experiment AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='fis' AND OLD.kind='experiment' BEGIN
 DELETE FROM aws_fis_faults WHERE experiment=OLD.seq;
 DELETE FROM aws_fis_experiments WHERE seq=OLD.seq;
END;
CREATE TABLE aws_flink_applications(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, name TEXT NOT NULL, description TEXT,
 runtime TEXT NOT NULL, mode TEXT, version INTEGER NOT NULL CHECK(version>=1),
 created_ms INTEGER NOT NULL, tags TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, UNIQUE(region,name));
CREATE TABLE aws_flink_versions(
 arn TEXT NOT NULL REFERENCES aws_flink_applications(arn) ON DELETE CASCADE,
 version INTEGER NOT NULL CHECK(version>=1), role TEXT NOT NULL, created_ms INTEGER NOT NULL, runtime TEXT, code TEXT,
 PRIMARY KEY(arn,version));
CREATE TABLE aws_flink_failed_starts(
 arn TEXT NOT NULL REFERENCES aws_flink_applications(arn) ON DELETE CASCADE,
 seq INTEGER NOT NULL, id TEXT NOT NULL, at_ms INTEGER NOT NULL, reason TEXT NOT NULL,
 PRIMARY KEY(arn,seq), UNIQUE(arn,id));
CREATE TABLE aws_opensearch_indexes(
	ix INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, domain_seq INTEGER NOT NULL, name TEXT NOT NULL, mappings TEXT NOT NULL,
	UNIQUE(region, domain_seq, name));
CREATE TABLE aws_opensearch_documents(
	doc INTEGER PRIMARY KEY, ix INTEGER NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL, bytes INTEGER NOT NULL, source TEXT NOT NULL,
	UNIQUE(ix, id));
CREATE TABLE aws_opensearch_terms(
	ix INTEGER NOT NULL, field TEXT NOT NULL, token TEXT NOT NULL, doc INTEGER NOT NULL,
	PRIMARY KEY(ix, field, token, doc)) WITHOUT ROWID;
CREATE TABLE aws_opensearch_reclaim(ix INTEGER PRIMARY KEY);
CREATE TRIGGER aws_opensearch_index_removed AFTER DELETE ON aws_opensearch_indexes
BEGIN
	INSERT OR IGNORE INTO aws_opensearch_reclaim(ix) VALUES(old.ix);
END;
CREATE TRIGGER aws_opensearch_domain_removed AFTER DELETE ON aws_catalog_resources
WHEN old.service='opensearch' AND old.kind='domain'
BEGIN
	DELETE FROM aws_opensearch_indexes WHERE region=old.region AND domain_seq=old.seq;
END;
CREATE TRIGGER aws_opensearch_collection_removed AFTER DELETE ON aws_catalog_resources
WHEN old.service='opensearchserverless' AND old.kind='collection'
BEGIN
	DELETE FROM aws_opensearch_indexes WHERE region=old.region AND domain_seq=old.seq;
END;
CREATE TABLE aws_scn_records(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 dataset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 key TEXT NOT NULL, source TEXT NOT NULL, size INTEGER NOT NULL, record TEXT NOT NULL);
CREATE INDEX aws_scn_records_key ON aws_scn_records(dataset, key);
CREATE INDEX aws_scn_records_size ON aws_scn_records(dataset, size);
CREATE TABLE aws_scn_insights(
 record_seq INTEGER PRIMARY KEY REFERENCES aws_scn_records(seq) ON DELETE CASCADE,
 status TEXT NOT NULL CHECK(status IN ('InProgress','PendingResolution','Completed')));
CREATE TABLE aws_scn_flows(
 flow TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 region TEXT NOT NULL, principal TEXT NOT NULL, role TEXT NOT NULL, source TEXT NOT NULL, target TEXT NOT NULL,
 position INTEGER NOT NULL, changed INTEGER NOT NULL);
CREATE INDEX aws_scn_flows_source ON aws_scn_flows(source);
CREATE TABLE aws_events_targets(
 rule TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL, position INTEGER NOT NULL, document TEXT NOT NULL,
 PRIMARY KEY(rule, id));
CREATE TABLE aws_events_deliveries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, bus TEXT NOT NULL, rule TEXT NOT NULL,
 target_id TEXT NOT NULL, target_arn TEXT NOT NULL, event_id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('DELIVERED','FAILED')), detail TEXT NOT NULL, at TEXT NOT NULL);
CREATE INDEX aws_events_deliveries_region ON aws_events_deliveries(region, seq);
CREATE TABLE aws_pipes_positions(
 pipe TEXT NOT NULL, shard INTEGER NOT NULL, stream INTEGER NOT NULL,
 position INTEGER NOT NULL,             -- the last record that is done
 batch_end INTEGER NOT NULL DEFAULT 0,  -- the last record of the failed batch to retry, or 0
 attempts INTEGER NOT NULL DEFAULT 0,   -- how often that batch failed
 retry_at INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(pipe, shard));
CREATE TRIGGER aws_pipes_delete_pipe AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='pipes' BEGIN
 DELETE FROM aws_pipes_positions WHERE pipe=OLD.arn;
END;
CREATE TABLE aws_scheduler_invocations(
 schedule TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 scheduled INTEGER NOT NULL, due INTEGER, execution TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
 started INTEGER NOT NULL DEFAULT 0, error_code TEXT NOT NULL DEFAULT '', error_message TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(schedule, scheduled));
CREATE INDEX aws_scheduler_invocations_due ON aws_scheduler_invocations(due);
CREATE TABLE aws_scheduler_attempts(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, schedule TEXT NOT NULL, target TEXT NOT NULL,
 execution TEXT NOT NULL, scheduled TEXT NOT NULL, attempt INTEGER NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('DELIVERED','FAILED','SKIPPED')), detail TEXT NOT NULL, at TEXT NOT NULL);
CREATE INDEX aws_scheduler_attempts_region ON aws_scheduler_attempts(region, seq);
CREATE TABLE aws_scheduler_events(
 attempt INTEGER PRIMARY KEY, function TEXT NOT NULL, event BLOB NOT NULL, accepted INTEGER NOT NULL,
 runner INTEGER NOT NULL DEFAULT 0);
CREATE TABLE aws_mb_networks(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 name TEXT NOT NULL, description TEXT, framework_version TEXT NOT NULL,
 edition TEXT NOT NULL CHECK(edition IN ('STARTER','STANDARD')),
 voting TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id));
CREATE TABLE aws_mb_members(
 region TEXT NOT NULL, id TEXT NOT NULL, network_id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 name TEXT NOT NULL, description TEXT, admin_username TEXT NOT NULL,
 logs TEXT, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,network_id) REFERENCES aws_mb_networks(region,id) ON DELETE CASCADE);
CREATE INDEX aws_mb_members_network ON aws_mb_members(region,network_id);
CREATE TABLE aws_mb_nodes(
 region TEXT NOT NULL, id TEXT NOT NULL, network_id TEXT NOT NULL, member_id TEXT NOT NULL,
 seq INTEGER NOT NULL UNIQUE, instance_type TEXT NOT NULL, availability_zone TEXT,
 state_db TEXT NOT NULL CHECK(state_db IN ('LevelDB','CouchDB')),
 logs TEXT, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,member_id) REFERENCES aws_mb_members(region,id) ON DELETE CASCADE);
CREATE INDEX aws_mb_nodes_member ON aws_mb_nodes(region,member_id);
CREATE TABLE aws_mb_proposals(
 region TEXT NOT NULL, id TEXT NOT NULL, network_id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 proposer_id TEXT NOT NULL, proposer_name TEXT NOT NULL, description TEXT,
 actions TEXT NOT NULL, voters INTEGER NOT NULL CHECK(voters>=1),
 status TEXT NOT NULL CHECK(status IN ('IN_PROGRESS','APPROVED','REJECTED','ACTION_FAILED')),
 tags TEXT NOT NULL, created_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,network_id) REFERENCES aws_mb_networks(region,id) ON DELETE CASCADE);
CREATE INDEX aws_mb_proposals_network ON aws_mb_proposals(region,network_id);
CREATE TABLE aws_mb_votes(
 region TEXT NOT NULL, proposal_id TEXT NOT NULL, member_id TEXT NOT NULL, member_name TEXT NOT NULL,
 vote TEXT NOT NULL CHECK(vote IN ('YES','NO')), seq INTEGER NOT NULL UNIQUE,
 PRIMARY KEY(region,proposal_id,member_id),
 FOREIGN KEY(region,proposal_id) REFERENCES aws_mb_proposals(region,id) ON DELETE CASCADE);
CREATE TABLE aws_mb_invitations(
 region TEXT NOT NULL, id TEXT NOT NULL, network_id TEXT NOT NULL, proposal_id TEXT NOT NULL,
 seq INTEGER NOT NULL UNIQUE,
 status TEXT NOT NULL CHECK(status IN ('PENDING','ACCEPTED','REJECTED')),
 tags TEXT NOT NULL, created_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,network_id) REFERENCES aws_mb_networks(region,id) ON DELETE CASCADE);
CREATE INDEX aws_mb_invitations_network ON aws_mb_invitations(region,network_id);
CREATE TABLE mwaa_folders(
 env INTEGER PRIMARY KEY, state TEXT NOT NULL, code BLOB NOT NULL);
CREATE TABLE mwaa_dags(
 env INTEGER NOT NULL, dag_id TEXT NOT NULL, file TEXT NOT NULL, paused INTEGER NOT NULL, active INTEGER NOT NULL,
 parsed_us INTEGER NOT NULL, last_us INTEGER, from_us INTEGER, to_us INTEGER, document TEXT NOT NULL, PRIMARY KEY(env, dag_id));
CREATE TABLE mwaa_import_errors(
 id INTEGER PRIMARY KEY AUTOINCREMENT, env INTEGER NOT NULL, file TEXT NOT NULL, at_us INTEGER NOT NULL, trace TEXT NOT NULL, UNIQUE(env, file));
CREATE TABLE mwaa_runs(
 id INTEGER PRIMARY KEY AUTOINCREMENT, env INTEGER NOT NULL, dag_id TEXT NOT NULL, run_id TEXT NOT NULL, logical_us INTEGER NOT NULL,
 state TEXT NOT NULL, look_us INTEGER, document TEXT NOT NULL, UNIQUE(env, dag_id, run_id), UNIQUE(env, dag_id, logical_us));
CREATE INDEX mwaa_runs_state ON mwaa_runs(env, state);
CREATE TABLE mwaa_instances(
 run INTEGER NOT NULL, position INTEGER NOT NULL, task_id TEXT NOT NULL, state TEXT NOT NULL, queued_us INTEGER NOT NULL, weight INTEGER NOT NULL,
 document TEXT NOT NULL, PRIMARY KEY(run, task_id));
CREATE INDEX mwaa_instances_state ON mwaa_instances(state, queued_us) WHERE state IN('queued','running');
CREATE TABLE mwaa_logs(
 run INTEGER NOT NULL, task_id TEXT NOT NULL, try INTEGER NOT NULL, content TEXT NOT NULL, PRIMARY KEY(run, task_id, try));
CREATE TABLE mwaa_xcoms(
 id INTEGER PRIMARY KEY AUTOINCREMENT, run INTEGER NOT NULL, task_id TEXT NOT NULL, key TEXT NOT NULL, at_us INTEGER NOT NULL,
 value TEXT NOT NULL, shown TEXT NOT NULL, UNIQUE(run, task_id, key));
CREATE TRIGGER mwaa_environment_cleanup AFTER DELETE ON aws_catalog_resources WHEN OLD.service='mwaa' AND OLD.kind='environment'
 BEGIN DELETE FROM mwaa_folders WHERE env=OLD.seq; DELETE FROM mwaa_dags WHERE env=OLD.seq;
 DELETE FROM mwaa_import_errors WHERE env=OLD.seq; DELETE FROM mwaa_runs WHERE env=OLD.seq; END;
CREATE TRIGGER mwaa_run_cleanup AFTER DELETE ON mwaa_runs
 BEGIN DELETE FROM mwaa_instances WHERE run=OLD.id; DELETE FROM mwaa_logs WHERE run=OLD.id; DELETE FROM mwaa_xcoms WHERE run=OLD.id; END;
CREATE TABLE aws_push_channels(
 app TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 platform TEXT NOT NULL CHECK(platform IN ('GCM','APNS')),
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 method TEXT NOT NULL,
 has_key INTEGER NOT NULL CHECK(has_key IN (0,1)),
 has_token INTEGER NOT NULL CHECK(has_token IN (0,1)),
 created TEXT NOT NULL, modified TEXT NOT NULL, version INTEGER NOT NULL,
 PRIMARY KEY(app, platform));
CREATE TABLE aws_push_messages(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 app TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 request_id TEXT NOT NULL, message_id TEXT NOT NULL, address TEXT NOT NULL, channel TEXT NOT NULL,
 status TEXT NOT NULL, status_code INTEGER NOT NULL, status_message TEXT NOT NULL,
 payload TEXT NOT NULL, trace_id TEXT NOT NULL, created TEXT NOT NULL);
CREATE INDEX aws_push_messages_app ON aws_push_messages(app, seq);
CREATE TABLE aws_ses_domain_identities (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, domain TEXT NOT NULL,
 zone_id TEXT NOT NULL, marker TEXT NOT NULL UNIQUE, first_token TEXT NOT NULL,
 second_token TEXT NOT NULL, third_token TEXT NOT NULL, UNIQUE(region,domain));
CREATE TABLE aws_ses_sink_messages (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT UNIQUE NOT NULL,
 sender TEXT NOT NULL, recipient TEXT NOT NULL, template TEXT NOT NULL, accepted_at TEXT NOT NULL,
 outcome TEXT NOT NULL CHECK(outcome IN ('delivered','rejected')), reason TEXT NOT NULL);
CREATE INDEX aws_ses_sink_region ON aws_ses_sink_messages(region,seq);
CREATE TABLE aws_ses_local_inbox (
 id TEXT PRIMARY KEY REFERENCES aws_ses_sink_messages(id) ON DELETE CASCADE, mime BLOB NOT NULL, sha256 BLOB NOT NULL CHECK(length(sha256)=32));
CREATE TABLE aws_sms_pool_identities(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, pool TEXT NOT NULL, identity TEXT NOT NULL,
 UNIQUE(pool, identity));
CREATE TABLE aws_sms_messages(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 destination TEXT NOT NULL, country TEXT NOT NULL, origination TEXT NOT NULL, pool TEXT NOT NULL,
 configuration_set TEXT NOT NULL, message_type TEXT NOT NULL CHECK(message_type IN ('','TRANSACTIONAL','PROMOTIONAL')),
 body TEXT NOT NULL, outcome TEXT NOT NULL CHECK(outcome IN ('SUCCESS','FAILURE')), accepted_ms INTEGER NOT NULL,
 feedback_enabled INTEGER NOT NULL CHECK(feedback_enabled IN (0,1)),
 feedback TEXT NOT NULL CHECK(feedback IN ('','RECEIVED','FAILED')), feedback_ms INTEGER NOT NULL);
CREATE INDEX aws_sms_messages_region ON aws_sms_messages(region, seq);
CREATE TABLE aws_sms_progress(
 message TEXT PRIMARY KEY REFERENCES aws_sms_messages(id) ON DELETE CASCADE,
 step INTEGER NOT NULL CHECK(step BETWEEN 0 AND 2));
CREATE TABLE aws_sms_publications(
 message TEXT NOT NULL REFERENCES aws_sms_messages(id) ON DELETE CASCADE,
 step INTEGER NOT NULL CHECK(step BETWEEN 0 AND 2), destination TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('PUBLISHED','FAILED')), detail TEXT NOT NULL, at_ms INTEGER NOT NULL,
 PRIMARY KEY(message, step, destination)) WITHOUT ROWID;
CREATE TABLE aws_social_signups(
	region TEXT NOT NULL, token TEXT NOT NULL, fixture TEXT NOT NULL,
	waba_id TEXT NOT NULL, meta_waba_id TEXT NOT NULL,
	phone_id TEXT NOT NULL, meta_phone_id TEXT NOT NULL,
	created_ms INTEGER NOT NULL,
	PRIMARY KEY(region, token));
CREATE TABLE aws_social_wabas(
	region TEXT NOT NULL, id TEXT NOT NULL, meta_id TEXT NOT NULL, link_ms INTEGER NOT NULL,
	destinations TEXT NOT NULL, tags TEXT NOT NULL,
	PRIMARY KEY(region, id));
CREATE INDEX aws_social_waba_order ON aws_social_wabas(region, link_ms, id);
CREATE TABLE aws_social_phones(
	region TEXT NOT NULL, id TEXT NOT NULL, waba TEXT NOT NULL, meta_id TEXT NOT NULL,
	number TEXT NOT NULL, localization TEXT NOT NULL, tags TEXT NOT NULL,
	PRIMARY KEY(region, id), UNIQUE(region, number),
	FOREIGN KEY(region, waba) REFERENCES aws_social_wabas(region, id) ON DELETE CASCADE);
CREATE TABLE aws_social_messages(
	seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, phone TEXT NOT NULL,
	id TEXT NOT NULL UNIQUE, customer TEXT NOT NULL, payload TEXT NOT NULL, sns_id TEXT NOT NULL, created_ms INTEGER NOT NULL,
	FOREIGN KEY(region, phone) REFERENCES aws_social_phones(region, id) ON DELETE CASCADE);
CREATE INDEX aws_social_message_order ON aws_social_messages(region, phone, seq);
CREATE TABLE aws_apprunner_operations(
 service_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 seq INTEGER NOT NULL, id TEXT NOT NULL UNIQUE, type TEXT NOT NULL, started_ms INTEGER NOT NULL,
 PRIMARY KEY(service_arn, seq));
CREATE TABLE aws_apprunner_deployments(
 operation_id TEXT PRIMARY KEY REFERENCES aws_apprunner_operations(id) ON DELETE CASCADE,
 ended_ms INTEGER, failed INTEGER NOT NULL DEFAULT 0);
CREATE INDEX aws_apprunner_deployments_open ON aws_apprunner_deployments(operation_id) WHERE ended_ms IS NULL;
CREATE TABLE aws_codeartifact_packages(
 id INTEGER PRIMARY KEY, repository TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, domain TEXT NOT NULL, format TEXT NOT NULL CHECK(format='generic'),
 namespace TEXT NOT NULL CHECK(namespace<>''), name TEXT NOT NULL, UNIQUE(repository, format, namespace, name));
CREATE TABLE aws_codeartifact_versions(
 id INTEGER PRIMARY KEY, package INTEGER NOT NULL REFERENCES aws_codeartifact_packages(id) ON DELETE CASCADE,
 version TEXT NOT NULL, revision TEXT NOT NULL, published_ms INTEGER NOT NULL,
 status TEXT NOT NULL CHECK(status IN('Published','Unfinished','Unlisted','Archived','Disposed')), UNIQUE(package, version));
CREATE TABLE aws_codeartifact_assets(
 id INTEGER PRIMARY KEY, version INTEGER NOT NULL REFERENCES aws_codeartifact_versions(id) ON DELETE CASCADE,
 region TEXT NOT NULL, name TEXT NOT NULL, size INTEGER NOT NULL CHECK(size = length(body)),
 md5 TEXT NOT NULL, sha1 TEXT NOT NULL, sha256 TEXT NOT NULL, sha512 TEXT NOT NULL, body BLOB NOT NULL, UNIQUE(version, name));
CREATE TABLE aws_codebuild_builds(
 region TEXT NOT NULL, id TEXT NOT NULL, project TEXT NOT NULL, project_seq INTEGER NOT NULL,
 number INTEGER NOT NULL, start_ms INTEGER NOT NULL, end_ms INTEGER NOT NULL, stop_ms INTEGER,
 timeout_min INTEGER NOT NULL, plan TEXT NOT NULL, snapshot TEXT NOT NULL,
 token TEXT NOT NULL, fingerprint TEXT NOT NULL,
 PRIMARY KEY(region, id), UNIQUE(region, project_seq, number));
CREATE INDEX aws_codebuild_builds_token ON aws_codebuild_builds(region, token);
CREATE TABLE aws_codebuild_deleted_tokens(
 region TEXT NOT NULL, token_hash BLOB NOT NULL, expires_ms INTEGER NOT NULL,
 PRIMARY KEY(region, token_hash));
CREATE INDEX aws_codebuild_deleted_expiry ON aws_codebuild_deleted_tokens(region, expires_ms);
CREATE TABLE aws_codebuild_numbers(
 region TEXT NOT NULL, project_seq INTEGER NOT NULL, next INTEGER NOT NULL,
 PRIMARY KEY(region, project_seq));
CREATE TABLE aws_codecommit_objects (
 repository TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 oid TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('blob','tree','commit')),
 body BLOB NOT NULL, PRIMARY KEY(repository,oid)
);
CREATE TABLE aws_codecommit_branches (
 seq INTEGER PRIMARY KEY, repository TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 name TEXT NOT NULL, tip TEXT NOT NULL, UNIQUE(repository,name),
 FOREIGN KEY(repository,tip) REFERENCES aws_codecommit_objects(repository,oid)
);
CREATE TABLE aws_codedeploy_deployments (
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 group_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 created_ms INTEGER NOT NULL, stopped_ms INTEGER, stop_rollback INTEGER, document TEXT NOT NULL);
CREATE INDEX aws_codedeploy_deployments_group ON aws_codedeploy_deployments(group_arn, seq);
CREATE TRIGGER aws_codedeploy_application_groups AFTER DELETE ON aws_catalog_resources
 WHEN old.service='codedeploy' AND old.kind='application' BEGIN
 DELETE FROM aws_catalog_resources WHERE service='codedeploy' AND kind='deploymentGroup' AND parent=old.id; END;
CREATE TABLE aws_codepipeline_versions(
 pipeline TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 version INTEGER NOT NULL CHECK(version>=1), declaration TEXT NOT NULL, PRIMARY KEY(pipeline,version));
CREATE TABLE aws_codepipeline_executions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 pipeline TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 version INTEGER NOT NULL, mode TEXT NOT NULL CHECK(mode IN ('SUPERSEDED','QUEUED')),
 status TEXT NOT NULL CHECK(status IN ('InProgress','Stopping','Stopped','Succeeded','Superseded','Failed','Cancelled')),
 stage INTEGER NOT NULL CHECK(stage>=0), place TEXT NOT NULL CHECK(place IN ('waiting','stage','done')),
 ending TEXT NOT NULL DEFAULT '' CHECK(ending IN ('','stop','cancel')), stop_reason TEXT,
 trigger_detail TEXT NOT NULL, token TEXT, start_ms INTEGER NOT NULL, update_ms INTEGER NOT NULL, trigger_type TEXT NOT NULL DEFAULT 'StartPipelineExecution', sources TEXT NOT NULL DEFAULT '{}',
 UNIQUE(pipeline,token));
CREATE INDEX aws_codepipeline_executions_pipeline ON aws_codepipeline_executions(pipeline,seq);
CREATE TABLE aws_codepipeline_stage_runs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 execution INTEGER NOT NULL REFERENCES aws_codepipeline_executions(seq) ON DELETE CASCADE,
 pipeline TEXT NOT NULL, stage TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('InProgress','Stopping','Stopped','Succeeded','Failed','Cancelled')),
 UNIQUE(execution,stage));
CREATE INDEX aws_codepipeline_stage_runs_stage ON aws_codepipeline_stage_runs(pipeline,stage,seq);
CREATE TABLE aws_codepipeline_actions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 execution INTEGER NOT NULL REFERENCES aws_codepipeline_executions(seq) ON DELETE CASCADE,
 pipeline TEXT NOT NULL, stage TEXT NOT NULL, action TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('InProgress','Succeeded','Failed','Abandoned')),
 start_ms INTEGER NOT NULL, update_ms INTEGER NOT NULL, deadline_ms INTEGER, token TEXT,
 answered INTEGER NOT NULL DEFAULT 0 CHECK(answered IN (0,1)), summary TEXT NOT NULL DEFAULT '',
 updated_by TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL, UNIQUE(execution,stage,action));
CREATE INDEX aws_codepipeline_actions_pipeline ON aws_codepipeline_actions(pipeline,seq);
CREATE TABLE aws_codepipeline_retried_actions(
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE,
 execution INTEGER NOT NULL REFERENCES aws_codepipeline_executions(seq) ON DELETE CASCADE,
 pipeline TEXT NOT NULL, stage TEXT NOT NULL, action TEXT NOT NULL, status TEXT NOT NULL,
 start_ms INTEGER NOT NULL, update_ms INTEGER NOT NULL, deadline_ms INTEGER, token TEXT,
 answered INTEGER NOT NULL, summary TEXT NOT NULL, updated_by TEXT NOT NULL, detail TEXT NOT NULL);
CREATE INDEX aws_codepipeline_retried_actions_execution ON aws_codepipeline_retried_actions(execution,stage);
CREATE TABLE aws_codepipeline_sources(
 pipeline TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 action TEXT NOT NULL, source TEXT NOT NULL, refs TEXT NOT NULL, PRIMARY KEY(pipeline,action));
CREATE TABLE aws_codepipeline_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL,
 execution TEXT NOT NULL, pipeline TEXT NOT NULL, version INTEGER NOT NULL, trigger_type TEXT NOT NULL, trigger_detail TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('Pipeline','Stage','Action')), status TEXT NOT NULL,
 stage TEXT NOT NULL DEFAULT '', action TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '{}',
 start_ms INTEGER, at_ms INTEGER NOT NULL);
CREATE TABLE aws_eb_events(
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		region TEXT NOT NULL, application TEXT NOT NULL, environment_id TEXT NOT NULL,
		environment TEXT NOT NULL, version TEXT NOT NULL, at_ms INTEGER NOT NULL,
		severity TEXT NOT NULL, message TEXT NOT NULL);
CREATE INDEX aws_eb_events_by_time ON aws_eb_events(region, at_ms);
CREATE TABLE aws_imagebuilder_builds(
 region TEXT NOT NULL, prefix TEXT NOT NULL, last INTEGER NOT NULL CHECK(last > 0),
 PRIMARY KEY(region, prefix));
CREATE TABLE aws_appconfig_versions(
 profile TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 number INTEGER NOT NULL, label TEXT, description TEXT NOT NULL, content_type TEXT NOT NULL,
 content BLOB NOT NULL, created_ms INTEGER NOT NULL, PRIMARY KEY(profile, number));
CREATE TABLE aws_appconfig_counters(
 owner TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('version','deployment')), next INTEGER NOT NULL CHECK(next>=1),
 PRIMARY KEY(owner, kind));
CREATE TABLE aws_appconfig_deployments(
 environment TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 number INTEGER NOT NULL, profile_id TEXT NOT NULL, strategy_id TEXT NOT NULL, config_name TEXT NOT NULL,
 version INTEGER NOT NULL, label TEXT, description TEXT NOT NULL,
 duration INTEGER NOT NULL, growth_type TEXT NOT NULL, growth REAL NOT NULL, bake INTEGER NOT NULL,
 started_ms INTEGER NOT NULL, stop TEXT CHECK(stop IN ('rolledBack','reverted')), stopped_ms INTEGER,
 PRIMARY KEY(environment, number), CHECK((stop IS NULL) = (stopped_ms IS NULL)));
CREATE TABLE aws_config_delivery_channels(
 region TEXT PRIMARY KEY, name TEXT NOT NULL, bucket TEXT NOT NULL, prefix TEXT);
CREATE TABLE aws_config_recorder_status(
 region TEXT PRIMARY KEY, recording INTEGER NOT NULL, last_start_ms INTEGER, last_stop_ms INTEGER,
 last_status TEXT NOT NULL, last_change_ms INTEGER);
CREATE TABLE aws_config_reevaluations(region TEXT PRIMARY KEY, started_ms INTEGER NOT NULL);
CREATE TABLE aws_config_resources(
 region TEXT NOT NULL, resource_type TEXT NOT NULL, resource_id TEXT NOT NULL, resource_name TEXT NOT NULL,
 arn TEXT NOT NULL, row_seq INTEGER NOT NULL, digest TEXT NOT NULL, deleted_ms INTEGER, latest_state INTEGER NOT NULL,
 PRIMARY KEY(region, resource_type, resource_id));
CREATE TABLE aws_config_items(
 state_id INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, resource_type TEXT NOT NULL,
 resource_id TEXT NOT NULL, resource_name TEXT NOT NULL, arn TEXT NOT NULL, capture_ms INTEGER NOT NULL,
 status TEXT NOT NULL, configuration TEXT NOT NULL, tags TEXT NOT NULL);
CREATE INDEX aws_config_items_resource ON aws_config_items(region, resource_type, resource_id, state_id);
CREATE TABLE aws_config_evaluations(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 rule_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, resource_type TEXT NOT NULL, resource_id TEXT NOT NULL, compliance TEXT NOT NULL,
 state_id INTEGER NOT NULL, revision TEXT NOT NULL, ordering_ms INTEGER NOT NULL, recorded_ms INTEGER NOT NULL,
 UNIQUE(rule_arn, resource_type, resource_id));
CREATE TABLE aws_config_rule_status(
 rule_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 activated_ms INTEGER NOT NULL, invoked_ms INTEGER, started INTEGER NOT NULL);
CREATE TABLE aws_cloudtrail_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, event_id TEXT NOT NULL UNIQUE,
 event_s INTEGER NOT NULL, source TEXT NOT NULL, name TEXT NOT NULL, read_only TEXT NOT NULL,
 username TEXT NOT NULL, access_key TEXT NOT NULL, record TEXT NOT NULL, resources TEXT NOT NULL DEFAULT '[]', synthetic INTEGER NOT NULL DEFAULT 0);
CREATE INDEX aws_cloudtrail_events_time ON aws_cloudtrail_events(region, event_s, seq);
CREATE INDEX aws_cloudtrail_events_recorded ON aws_cloudtrail_events(region, synthetic, seq);
CREATE TABLE aws_dlm_slots(
 policy TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 role TEXT NOT NULL, slot INTEGER);
CREATE INDEX aws_dlm_slots_due ON aws_dlm_slots(slot);
CREATE TABLE aws_dlm_runs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 policy TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 slot TEXT NOT NULL, ran TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('SUCCEEDED','FAILED','SKIPPED')),
 created INTEGER NOT NULL, deleted INTEGER NOT NULL, detail TEXT NOT NULL);
CREATE INDEX aws_dlm_runs_policy ON aws_dlm_runs(policy, seq);
CREATE TABLE aws_amp_alertmanager(
 workspace TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 data BLOB NOT NULL, token TEXT NOT NULL, created_ms INTEGER NOT NULL, modified_ms INTEGER NOT NULL);
CREATE TABLE aws_amp_series(
 id INTEGER PRIMARY KEY, workspace TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 labels TEXT NOT NULL, UNIQUE(workspace, labels));
CREATE TABLE aws_amp_samples(
 series INTEGER NOT NULL REFERENCES aws_amp_series(id) ON DELETE CASCADE,
 ts_ms INTEGER NOT NULL, bits INTEGER NOT NULL, PRIMARY KEY(series, ts_ms)) WITHOUT ROWID;
CREATE INDEX aws_amp_samples_by_time ON aws_amp_samples(ts_ms);
CREATE TABLE aws_amp_recorded_series(
 id INTEGER PRIMARY KEY, workspace TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 labels TEXT NOT NULL, UNIQUE(workspace, labels));
CREATE TABLE aws_amp_recorded_samples(
 series INTEGER NOT NULL REFERENCES aws_amp_recorded_series(id) ON DELETE CASCADE,
 ts_ms INTEGER NOT NULL, bits INTEGER NOT NULL, PRIMARY KEY(series, ts_ms)) WITHOUT ROWID;
CREATE INDEX aws_amp_recorded_samples_by_time ON aws_amp_recorded_samples(ts_ms);
CREATE TABLE aws_amp_rule_groups(
 namespace TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, name TEXT NOT NULL,
 version TEXT NOT NULL, evaluated_ms INTEGER NOT NULL, state TEXT NOT NULL, PRIMARY KEY(namespace, name)) WITHOUT ROWID;
CREATE TABLE aws_sc_products(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, id TEXT NOT NULL, view_id TEXT NOT NULL, name TEXT NOT NULL,
	document TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
	UNIQUE(region, id));
CREATE TABLE aws_sc_artifacts(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, product TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
	description TEXT NOT NULL, template_url TEXT NOT NULL, template TEXT NOT NULL,
	active INTEGER NOT NULL, guidance TEXT NOT NULL, created_ms INTEGER NOT NULL,
	UNIQUE(region, id),
	FOREIGN KEY(region, product) REFERENCES aws_sc_products(region, id) ON DELETE CASCADE);
CREATE TABLE aws_sc_tokens(
	region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
	product TEXT NOT NULL, artifact TEXT NOT NULL,
	PRIMARY KEY(region, operation, token),
	FOREIGN KEY(region, product) REFERENCES aws_sc_products(region, id) ON DELETE CASCADE);
CREATE TABLE aws_sc_principals(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	portfolio TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
	principal_arn TEXT NOT NULL, principal_type TEXT NOT NULL,
	UNIQUE(portfolio, principal_arn));
CREATE TABLE aws_sc_portfolio_products(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, portfolio TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
	product TEXT NOT NULL, path_id TEXT NOT NULL,
	UNIQUE(portfolio, product), UNIQUE(region, path_id),
	FOREIGN KEY(region, product) REFERENCES aws_sc_products(region, id));
CREATE TABLE aws_sc_provisioned(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL UNIQUE, owner TEXT NOT NULL,
	product TEXT NOT NULL, artifact TEXT NOT NULL, path_id TEXT NOT NULL,
	status TEXT NOT NULL, status_message TEXT NOT NULL, stack_id TEXT NOT NULL,
	token TEXT NOT NULL, fingerprint TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
	last_record TEXT NOT NULL, last_provisioning_record TEXT NOT NULL, last_success_record TEXT NOT NULL,
	UNIQUE(region, id));
CREATE TABLE aws_sc_records(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, id TEXT NOT NULL, record_type TEXT NOT NULL, status TEXT NOT NULL,
	pp_id TEXT NOT NULL, pp_name TEXT NOT NULL, product TEXT NOT NULL, artifact TEXT NOT NULL,
	path_id TEXT NOT NULL, errors TEXT NOT NULL, tags TEXT NOT NULL,
	created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
	UNIQUE(region, id));
CREATE TABLE aws_acm_certificates(
 arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0),
 chain TEXT NOT NULL,
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0));
CREATE TABLE aws_acm_test_authorities(
 family TEXT PRIMARY KEY CHECK(family IN ('RSA','ECDSA')),
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0),
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0));
CREATE TABLE aws_pca_keys(
 ca_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0),
 csr BLOB NOT NULL CHECK(typeof(csr)='blob' AND length(csr)>0));
CREATE TABLE aws_pca_authority_certificates(
 ca_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0),
 chain TEXT NOT NULL);
CREATE TABLE aws_pca_certificates(
 ca_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 serial TEXT NOT NULL,
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0),
 self_signed INTEGER NOT NULL CHECK(self_signed IN (0,1)),
 issued_ms INTEGER NOT NULL, revoked_ms INTEGER, reason TEXT,
 CHECK((revoked_ms IS NULL) = (reason IS NULL)),
 PRIMARY KEY(ca_arn, serial));
CREATE TABLE aws_pca_issue_tokens(
 ca_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 token TEXT NOT NULL, fingerprint TEXT NOT NULL, serial TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(ca_arn, token));
CREATE TABLE aws_detective_members(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	graph_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	account_id TEXT NOT NULL CHECK(length(account_id)=12 AND account_id NOT GLOB '*[^0-9]*'),
	email TEXT NOT NULL CHECK(length(email) BETWEEN 1 AND 64),
	status TEXT NOT NULL CHECK(status IN ('INVITED','VERIFICATION_FAILED')),
	invited_ms INTEGER CHECK((status='INVITED')=(invited_ms IS NOT NULL)),
	updated_ms INTEGER NOT NULL,
	UNIQUE(graph_arn,account_id));
CREATE TABLE aws_ram_associations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 share TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 principal TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 UNIQUE(share, principal));
CREATE TABLE aws_ram_invitations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 share TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 receiver TEXT NOT NULL, sent_ms INTEGER NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('PENDING','ACCEPTED','REJECTED')),
 UNIQUE(share, receiver));
CREATE TABLE aws_ram_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 share TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 resource TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 UNIQUE(share, resource));
CREATE INDEX aws_ram_resources_resource ON aws_ram_resources(resource);
CREATE TABLE aws_ram_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(region, operation, token));
CREATE TABLE aws_securityhub_hub(
	region TEXT PRIMARY KEY,
	subscribed_ms INTEGER NOT NULL,
	generator TEXT NOT NULL CHECK(generator IN ('STANDARD_CONTROL','SECURITY_CONTROL')),
	tags TEXT NOT NULL,
	disabled_ms INTEGER);
CREATE TABLE aws_securityhub_standard(
	region TEXT NOT NULL,
	standard TEXT NOT NULL,
	enabled_ms INTEGER NOT NULL,
	PRIMARY KEY(region, standard));
CREATE TABLE aws_securityhub_control(
	region TEXT NOT NULL,
	standard TEXT NOT NULL,
	control TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('ENABLED','DISABLED')),
	reason TEXT NOT NULL,
	updated_ms INTEGER NOT NULL,
	PRIMARY KEY(region, standard, control),
	FOREIGN KEY(region, standard) REFERENCES aws_securityhub_standard(region, standard) ON DELETE CASCADE);
CREATE TABLE aws_securityhub_member(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL,
	account_id TEXT NOT NULL,
	email TEXT NOT NULL,
	updated_ms INTEGER NOT NULL,
	UNIQUE(region, account_id));
CREATE TABLE aws_securityhub_finding(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL,
	product_arn TEXT NOT NULL,
	id TEXT NOT NULL,
	updated_ms INTEGER NOT NULL,
	archived INTEGER NOT NULL CHECK(archived IN (0,1)),
	expires_ms INTEGER NOT NULL,
	customer TEXT NOT NULL,
	attributes TEXT NOT NULL,
	document TEXT NOT NULL,
	UNIQUE(region, product_arn, id));
CREATE TABLE aws_securityhub_finding_field(
	seq INTEGER NOT NULL REFERENCES aws_securityhub_finding(seq) ON DELETE CASCADE,
	attribute TEXT NOT NULL,
	key TEXT NOT NULL,
	value TEXT NOT NULL);
CREATE INDEX aws_securityhub_finding_field_pair ON aws_securityhub_finding_field(attribute, key, value);
CREATE INDEX aws_securityhub_finding_field_seq ON aws_securityhub_finding_field(seq);
CREATE TABLE aws_shield_subscription(
	id INTEGER PRIMARY KEY CHECK(id=1),
	subscription_id TEXT NOT NULL,
	start_time INTEGER NOT NULL,
	auto_renew TEXT NOT NULL CHECK(auto_renew IN ('ENABLED','DISABLED')),
	proactive TEXT NOT NULL CHECK(proactive IN ('','ENABLED','DISABLED')),
	contacts TEXT NOT NULL,
	drt_role TEXT NOT NULL,
	drt_buckets TEXT NOT NULL);
CREATE TABLE aws_shield_attacks(
	position INTEGER PRIMARY KEY,
	attack_id TEXT NOT NULL UNIQUE CHECK(attack_id GLOB 'synthetic-*'),
	document TEXT NOT NULL);
CREATE TABLE aws_signer_keys(
 profile_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0),
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0));
CREATE TABLE aws_signer_jobs(
 job_id TEXT PRIMARY KEY,
 region TEXT NOT NULL,
 profile_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 profile_name TEXT NOT NULL, profile_version TEXT NOT NULL, platform_id TEXT NOT NULL,
 seq INTEGER NOT NULL,
 created_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL, visible_until_ms INTEGER NOT NULL,
 requested_by TEXT NOT NULL,
 revoked_ms INTEGER, revoked_by TEXT, reason TEXT,
 CHECK((revoked_ms IS NULL) = (reason IS NULL) AND (revoked_ms IS NULL) = (revoked_by IS NULL)));
CREATE INDEX aws_signer_jobs_region ON aws_signer_jobs(region, seq);
CREATE TABLE aws_signer_objects(
 job_id TEXT PRIMARY KEY REFERENCES aws_signer_jobs(job_id) ON DELETE CASCADE,
 token TEXT NOT NULL UNIQUE,
 source_bucket TEXT NOT NULL, source_key TEXT NOT NULL, source_version TEXT NOT NULL,
 signed_bucket TEXT NOT NULL, signed_key TEXT NOT NULL);
CREATE TABLE aws_vp_schemas(store TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, schema TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE aws_vp_policies(seq INTEGER PRIMARY KEY AUTOINCREMENT, store TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, id TEXT NOT NULL, effect TEXT NOT NULL, statement TEXT NOT NULL, description TEXT, created TEXT NOT NULL, updated TEXT NOT NULL, UNIQUE(store,id));
CREATE TABLE aws_vp_tokens(store TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL, policy TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(store,token), FOREIGN KEY(store,policy) REFERENCES aws_vp_policies(store,id) ON DELETE CASCADE);
CREATE TABLE aws_cd_schemas(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('published','applied')),
 name TEXT NOT NULL, version TEXT NOT NULL, directory_id TEXT, facets TEXT NOT NULL,
 seq INTEGER NOT NULL UNIQUE, created_ms INTEGER NOT NULL);
CREATE TABLE aws_cd_directories(
 region TEXT NOT NULL, id TEXT NOT NULL, arn TEXT NOT NULL UNIQUE, name TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('ENABLED','DISABLED','DELETED')),
 applied_arn TEXT NOT NULL, root_id TEXT NOT NULL, tags TEXT NOT NULL,
 seq INTEGER NOT NULL UNIQUE, created_ms INTEGER NOT NULL, deleted_ms INTEGER,
 PRIMARY KEY(region,id));
CREATE UNIQUE INDEX aws_cd_directories_live_name ON aws_cd_directories(region,name) WHERE state<>'DELETED';
CREATE TABLE aws_cd_objects(
 region TEXT NOT NULL, directory_id TEXT NOT NULL, id TEXT NOT NULL,
 object_type TEXT NOT NULL CHECK(object_type IN ('NODE','LEAF_NODE')), facets TEXT NOT NULL,
 seq INTEGER NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,directory_id,id),
 FOREIGN KEY(region,directory_id) REFERENCES aws_cd_directories(region,id) ON DELETE CASCADE);
CREATE TABLE aws_cd_attributes(
 region TEXT NOT NULL, directory_id TEXT NOT NULL, object_id TEXT NOT NULL,
 facet TEXT NOT NULL, name TEXT NOT NULL, value TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,directory_id,object_id,facet,name),
 FOREIGN KEY(region,directory_id,object_id) REFERENCES aws_cd_objects(region,directory_id,id) ON DELETE CASCADE);
CREATE TABLE aws_cd_links(
 region TEXT NOT NULL, directory_id TEXT NOT NULL, parent_id TEXT NOT NULL, link_name TEXT NOT NULL,
 child_id TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,directory_id,parent_id,link_name),
 FOREIGN KEY(region,directory_id,parent_id) REFERENCES aws_cd_objects(region,directory_id,id) ON DELETE CASCADE,
 FOREIGN KEY(region,directory_id,child_id) REFERENCES aws_cd_objects(region,directory_id,id) ON DELETE CASCADE);
CREATE INDEX aws_cd_links_child ON aws_cd_links(region,directory_id,child_id,seq);
CREATE TABLE aws_fms_admin(
	id INTEGER PRIMARY KEY CHECK(id=1),
	account TEXT NOT NULL,
	organization TEXT NOT NULL,
	associated_ms INTEGER NOT NULL);
CREATE TABLE aws_guardduty_findings(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 detector_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE, type TEXT NOT NULL, severity REAL NOT NULL, resource_type TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 archived INTEGER NOT NULL CHECK(archived IN (0,1)),
 feedback TEXT CHECK(feedback IS NULL OR feedback IN ('USEFUL','NOT_USEFUL')), comments TEXT);
CREATE INDEX aws_guardduty_findings_detector ON aws_guardduty_findings(detector_arn, seq);
CREATE TABLE aws_guardduty_members(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 detector_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 account_id TEXT NOT NULL, email TEXT NOT NULL, updated_ms INTEGER NOT NULL,
 UNIQUE(detector_arn, account_id));
CREATE TABLE aws_guardduty_page_key(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
CREATE TABLE aws_guardduty_finding_events(
 event_id TEXT PRIMARY KEY,
 finding_id TEXT NOT NULL UNIQUE REFERENCES aws_guardduty_findings(id) ON DELETE CASCADE,
 rule TEXT NOT NULL, record TEXT NOT NULL);
CREATE TABLE aws_sso_assignments(
 instance INTEGER NOT NULL, permission_set INTEGER NOT NULL, account TEXT NOT NULL,
 principal_type TEXT NOT NULL, principal_id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 active_ms INTEGER NOT NULL, removed_ms INTEGER,
 PRIMARY KEY(permission_set, account, principal_type, principal_id));
CREATE INDEX aws_sso_assignments_instance ON aws_sso_assignments(instance, seq);
CREATE TABLE aws_sso_assignment_requests(
 request_id TEXT PRIMARY KEY, instance INTEGER NOT NULL, deletion INTEGER NOT NULL,
 permission_set_arn TEXT NOT NULL, account TEXT NOT NULL, principal_type TEXT NOT NULL,
 principal_id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, created_ms INTEGER NOT NULL,
 done_ms INTEGER NOT NULL);
CREATE INDEX aws_sso_assignment_requests_instance ON aws_sso_assignment_requests(instance, seq);
CREATE TABLE aws_macie_findings(
		n INTEGER PRIMARY KEY AUTOINCREMENT,
		region TEXT NOT NULL, id TEXT NOT NULL, job_id TEXT NOT NULL,
		bucket TEXT NOT NULL, object_key TEXT NOT NULL,
		severity INTEGER NOT NULL CHECK(severity BETWEEN 1 AND 3),
		created_ms INTEGER NOT NULL, document TEXT NOT NULL,
		UNIQUE(region, id));
CREATE INDEX aws_macie_findings_region ON aws_macie_findings(region, created_ms);
CREATE TABLE aws_nsm_web_acls(
 region TEXT NOT NULL, policies TEXT NOT NULL, arn TEXT NOT NULL, PRIMARY KEY(region, policies));
CREATE TRIGGER aws_nsm_stage_deleted BEFORE DELETE ON aws_apigateway_stages BEGIN
		DELETE FROM aws_wafv2_associations WHERE region=OLD.region AND api_id=OLD.api_id AND stage_name=OLD.name
			AND EXISTS(SELECT 1 FROM aws_nsm_web_acls m WHERE m.region=OLD.region AND substr(m.arn,-36)=acl_id);
	END;
CREATE TABLE aws_paymentcrypto_keys(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, arn TEXT NOT NULL UNIQUE,
 usage TEXT NOT NULL, class TEXT NOT NULL, algorithm TEXT NOT NULL, modes TEXT NOT NULL,
 kcv TEXT NOT NULL, kcv_algorithm TEXT NOT NULL,
 exportable INTEGER NOT NULL, enabled INTEGER NOT NULL,
 created_ms INTEGER NOT NULL, start_ms INTEGER, stop_ms INTEGER, delete_ms INTEGER,
 material BLOB);
CREATE INDEX aws_paymentcrypto_keys_region ON aws_paymentcrypto_keys(region, seq);
CREATE TABLE aws_paymentcrypto_tags(
 arn TEXT NOT NULL REFERENCES aws_paymentcrypto_keys(arn) ON DELETE CASCADE,
 tag TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(arn, tag));
CREATE TABLE aws_paymentcrypto_aliases(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, name TEXT NOT NULL, key_arn TEXT,
 UNIQUE(region, name));
CREATE TABLE aws_continuum_decisions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 token TEXT NOT NULL, purl TEXT NOT NULL,
 mode TEXT NOT NULL CHECK(mode IN ('NONE','AUDIT','ENFORCE')),
 reason TEXT NOT NULL CHECK(reason IN ('NO_DENY_MATCH','POLICY_RULE_MATCHED','MALICIOUS_PACKAGE')),
 evidence TEXT NOT NULL, records INTEGER NOT NULL, bytes INTEGER NOT NULL, completed_ms INTEGER NOT NULL,
 CHECK((mode='NONE')=(reason='NO_DENY_MATCH')), CHECK(reason!='MALICIOUS_PACKAGE' OR mode='ENFORCE'));
CREATE INDEX aws_continuum_decisions_region ON aws_continuum_decisions(region,seq,bytes,completed_ms);
CREATE INDEX aws_continuum_decisions_token ON aws_continuum_decisions(region,token);
CREATE TABLE aws_securitylake_lakes(region TEXT PRIMARY KEY, document TEXT NOT NULL, tags TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE aws_securitylake_aws_sources(region TEXT NOT NULL, source TEXT NOT NULL, account TEXT NOT NULL, version TEXT NOT NULL, seq INTEGER NOT NULL, PRIMARY KEY(region, source, account));
CREATE TABLE aws_securitylake_custom_sources(region TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL, document TEXT NOT NULL, seq INTEGER NOT NULL, created TEXT NOT NULL, PRIMARY KEY(region, name));
CREATE TABLE aws_securitylake_subscribers(id TEXT PRIMARY KEY, region TEXT NOT NULL, document TEXT NOT NULL, tags TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE INDEX aws_securitylake_subscribers_region ON aws_securitylake_subscribers(region, seq);
CREATE TABLE aws_securitylake_collection(
 region TEXT PRIMARY KEY, seq INTEGER NOT NULL, tried_s INTEGER NOT NULL DEFAULT 0,
 objects INTEGER NOT NULL DEFAULT 0, bytes INTEGER NOT NULL DEFAULT 0, refused INTEGER NOT NULL DEFAULT 0);
CREATE TABLE aws_appsync_schemas(api TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, definition BLOB, status TEXT NOT NULL CHECK(status IN ('SUCCESS','FAILED')), details TEXT NOT NULL);
CREATE TABLE aws_appsync_resolvers(seq INTEGER PRIMARY KEY AUTOINCREMENT, api TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, type_name TEXT NOT NULL, field_name TEXT NOT NULL, data_source TEXT NOT NULL, document TEXT NOT NULL, UNIQUE(api,type_name,field_name));
CREATE TABLE aws_devicefarm_uploads(
 arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 body BLOB NOT NULL);
CREATE TABLE aws_ga_listeners(
 arn TEXT PRIMARY KEY, accelerator_arn TEXT NOT NULL,
 protocol TEXT NOT NULL CHECK(protocol IN ('TCP','UDP')),
 client_affinity TEXT NOT NULL CHECK(client_affinity IN ('NONE','SOURCE_IP')),
 port_ranges TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE);
CREATE INDEX aws_ga_listeners_accelerator ON aws_ga_listeners(accelerator_arn);
CREATE TABLE aws_ga_endpoint_groups(
 arn TEXT PRIMARY KEY, listener_arn TEXT NOT NULL REFERENCES aws_ga_listeners(arn),
 accelerator_arn TEXT NOT NULL, region TEXT NOT NULL,
 traffic_dial REAL NOT NULL CHECK(traffic_dial BETWEEN 0 AND 100),
 health_port INTEGER CHECK(health_port IS NULL OR health_port BETWEEN 1 AND 65535),
 health_protocol TEXT NOT NULL CHECK(health_protocol IN ('TCP','HTTP','HTTPS')),
 health_path TEXT, interval_seconds INTEGER NOT NULL CHECK(interval_seconds IN (10,30)),
 threshold INTEGER NOT NULL CHECK(threshold BETWEEN 1 AND 10),
 port_overrides TEXT NOT NULL, endpoints TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 UNIQUE(listener_arn, region));
CREATE INDEX aws_ga_groups_accelerator ON aws_ga_endpoint_groups(accelerator_arn);
CREATE TABLE aws_location_geofences(collection TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL, geometry TEXT NOT NULL, properties TEXT NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL, PRIMARY KEY(collection, id));
CREATE TABLE aws_location_inside(collection TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 device TEXT NOT NULL, geofences TEXT NOT NULL, updated INTEGER NOT NULL, PRIMARY KEY(collection, device));
CREATE TABLE aws_location_positions(seq INTEGER PRIMARY KEY AUTOINCREMENT, tracker TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 device TEXT NOT NULL, sample INTEGER NOT NULL, received INTEGER NOT NULL, position TEXT NOT NULL, accuracy TEXT NOT NULL, properties TEXT NOT NULL);
CREATE INDEX aws_location_positions_device ON aws_location_positions(tracker, device, sample);
CREATE TABLE aws_location_consumers(tracker TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 collection TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, PRIMARY KEY(tracker, collection));
CREATE INDEX aws_location_consumers_collection ON aws_location_consumers(collection);
CREATE TABLE aws_location_events(seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, at INTEGER NOT NULL, document TEXT NOT NULL);
CREATE INDEX aws_location_events_region ON aws_location_events(region, seq);
CREATE TABLE aws_location_places(seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, document TEXT NOT NULL);
CREATE TABLE aws_cwan_core_networks(
 id TEXT PRIMARY KEY, global_network TEXT NOT NULL, description TEXT NOT NULL,
 created_ms INTEGER NOT NULL, tags TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 live INTEGER, versions INTEGER NOT NULL CHECK(versions>=0), generation INTEGER NOT NULL);
CREATE TABLE aws_cwan_policy_versions(
 core TEXT NOT NULL REFERENCES aws_cwan_core_networks(id) ON DELETE CASCADE,
 version INTEGER NOT NULL CHECK(version>=1), document TEXT NOT NULL, description TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('READY_TO_EXECUTE','EXECUTION_SUCCEEDED','OUT_OF_DATE')),
 PRIMARY KEY(core, version));
CREATE TABLE aws_cwan_attachments(
 id TEXT PRIMARY KEY, core TEXT NOT NULL REFERENCES aws_cwan_core_networks(id),
 vpc_arn TEXT NOT NULL, subnets TEXT NOT NULL, edge TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('PENDING_ATTACHMENT_ACCEPTANCE','AVAILABLE','REJECTED')),
 segment TEXT NOT NULL, rule INTEGER NOT NULL, options TEXT NOT NULL, tags TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE);
CREATE INDEX aws_cwan_attachments_core ON aws_cwan_attachments(core, seq);
CREATE TABLE aws_arc_control_panels(
 arn TEXT PRIMARY KEY, id TEXT NOT NULL UNIQUE, cluster_arn TEXT NOT NULL, name TEXT NOT NULL,
 is_default INTEGER NOT NULL CHECK(is_default IN (0,1)), tags TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE);
CREATE UNIQUE INDEX aws_arc_default_panel ON aws_arc_control_panels(cluster_arn) WHERE is_default=1;
CREATE TABLE aws_arc_routing_controls(
 arn TEXT PRIMARY KEY, id TEXT NOT NULL UNIQUE,
 panel_arn TEXT NOT NULL REFERENCES aws_arc_control_panels(arn),
 name TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('On','Off')), seq INTEGER NOT NULL UNIQUE);
CREATE INDEX aws_arc_controls_panel ON aws_arc_routing_controls(panel_arn);
CREATE TABLE aws_arc_safety_rules(
 arn TEXT PRIMARY KEY, id TEXT NOT NULL UNIQUE,
 panel_arn TEXT NOT NULL REFERENCES aws_arc_control_panels(arn),
 kind TEXT NOT NULL CHECK(kind IN ('ASSERTION','GATING')), name TEXT NOT NULL,
 rule_type TEXT NOT NULL CHECK(rule_type IN ('ATLEAST','AND','OR')),
 threshold INTEGER NOT NULL CHECK(threshold>=0), inverted INTEGER NOT NULL CHECK(inverted IN (0,1)),
 wait_ms INTEGER NOT NULL CHECK(wait_ms>=0), last_change_ms INTEGER,
 tags TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, UNIQUE(panel_arn, name));
CREATE TABLE aws_arc_rule_controls(
 rule_arn TEXT NOT NULL REFERENCES aws_arc_safety_rules(arn) ON DELETE CASCADE,
 role TEXT NOT NULL CHECK(role IN ('asserted','gating','target')),
 control_arn TEXT NOT NULL REFERENCES aws_arc_routing_controls(arn),
 ordinal INTEGER NOT NULL, PRIMARY KEY(rule_arn, role, control_arn));
CREATE INDEX aws_arc_rule_controls_control ON aws_arc_rule_controls(control_arn);
CREATE TABLE aws_arc_zonal_shifts(
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 resource TEXT NOT NULL REFERENCES aws_elb_load_balancers(arn) ON DELETE CASCADE,
 away_from TEXT NOT NULL, comment TEXT NOT NULL, started_ms INTEGER NOT NULL,
 expires_ms INTEGER NOT NULL CHECK(expires_ms>started_ms),
 canceled INTEGER NOT NULL DEFAULT 0 CHECK(canceled IN (0,1)));
CREATE INDEX aws_arc_zonal_shifts_by_resource ON aws_arc_zonal_shifts(resource,seq);
CREATE TABLE aws_backup_plan_versions(
 plan_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 version TEXT NOT NULL, plan TEXT NOT NULL, created_ms INTEGER NOT NULL,
 seq INTEGER NOT NULL, PRIMARY KEY(plan_arn, version), UNIQUE(plan_arn, seq));
CREATE TABLE aws_backup_selections(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 plan_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 name TEXT NOT NULL, role TEXT NOT NULL, selection TEXT NOT NULL, creator TEXT NOT NULL, created_ms INTEGER NOT NULL);
CREATE INDEX aws_backup_selections_plan ON aws_backup_selections(plan_arn);
CREATE TABLE aws_backup_rp_records(
 rp_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 stamp INTEGER NOT NULL, dims TEXT NOT NULL, measure TEXT NOT NULL, kind TEXT NOT NULL, value TEXT NOT NULL, version INTEGER NOT NULL,
 PRIMARY KEY(rp_arn, stamp, dims, measure));
CREATE TABLE aws_backup_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL, job TEXT NOT NULL,
 vault TEXT NOT NULL, resource_arn TEXT NOT NULL, resource_type TEXT NOT NULL, state TEXT NOT NULL,
 created_ms INTEGER NOT NULL, completed_ms INTEGER NOT NULL);
CREATE INDEX aws_backup_jobs_region ON aws_backup_jobs(region, seq);
CREATE TABLE aws_backup_restore_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL, job TEXT NOT NULL,
 resource_type TEXT NOT NULL, status TEXT NOT NULL, created_ms INTEGER NOT NULL, completed_ms INTEGER NOT NULL);
CREATE INDEX aws_backup_restore_jobs_region ON aws_backup_restore_jobs(region, seq);
CREATE TABLE aws_backup_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
 result TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(region, operation, token));
CREATE TABLE aws_timestream_records (
 table_seq INTEGER NOT NULL, stamp INTEGER NOT NULL, dims TEXT NOT NULL, measure TEXT NOT NULL,
 kind TEXT NOT NULL, value TEXT NOT NULL, version INTEGER NOT NULL, expires INTEGER NOT NULL,
 PRIMARY KEY(table_seq,stamp,dims,measure));
CREATE INDEX aws_timestream_record_expiry ON aws_timestream_records(expires);
CREATE TABLE aws_timestream_queries (
 id TEXT PRIMARY KEY, table_seq INTEGER NOT NULL, region TEXT NOT NULL, principal TEXT NOT NULL, statement TEXT NOT NULL,
 client TEXT NOT NULL, page_size INTEGER NOT NULL, created INTEGER NOT NULL, reply TEXT NOT NULL,
 UNIQUE(region,principal,client));
CREATE TABLE aws_timestream_pages (
 token TEXT PRIMARY KEY, query_id TEXT NOT NULL REFERENCES aws_timestream_queries(id) ON DELETE CASCADE,
 offset_rows INTEGER NOT NULL, uses INTEGER NOT NULL DEFAULT 0, superseded INTEGER NOT NULL DEFAULT 0, UNIQUE(query_id,offset_rows));
CREATE TRIGGER aws_timestream_table_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='timestream-write' AND OLD.kind='table' BEGIN
 DELETE FROM aws_timestream_records WHERE table_seq=OLD.seq;
 DELETE FROM aws_timestream_queries WHERE table_seq=OLD.seq;
 END;
CREATE TABLE aws_datasync_locations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 bucket TEXT NOT NULL CHECK(length(bucket) BETWEEN 1 AND 255), subdirectory TEXT NOT NULL,
 storage_class TEXT NOT NULL CHECK(storage_class IN ('STANDARD','INTELLIGENT_TIERING')),
 role_arn TEXT NOT NULL, created_ms INTEGER NOT NULL, tags TEXT NOT NULL);
CREATE INDEX aws_datasync_locations_region ON aws_datasync_locations(region,seq);
CREATE TABLE aws_datasync_tasks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL, name TEXT,
 source_arn TEXT NOT NULL REFERENCES aws_datasync_locations(arn),
 destination_arn TEXT NOT NULL REFERENCES aws_datasync_locations(arn),
 mode TEXT NOT NULL CHECK(mode IN ('BASIC','ENHANCED')),
 options TEXT NOT NULL, includes TEXT NOT NULL, excludes TEXT NOT NULL,
 created_ms INTEGER NOT NULL, tags TEXT NOT NULL);
CREATE INDEX aws_datasync_tasks_region ON aws_datasync_tasks(region,seq);
CREATE TABLE aws_datasync_executions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 task_arn TEXT NOT NULL REFERENCES aws_datasync_tasks(arn) ON DELETE CASCADE,
 status TEXT NOT NULL CHECK(status IN ('QUEUED','LAUNCHING','SUCCESS','ERROR')),
 options TEXT NOT NULL, includes TEXT NOT NULL, excludes TEXT NOT NULL,
 start_ms INTEGER NOT NULL, launch_ms INTEGER, end_ms INTEGER,
 result TEXT NOT NULL, tags TEXT NOT NULL,
 CHECK(status<>'QUEUED' OR launch_ms IS NULL),
 CHECK(status<>'LAUNCHING' OR launch_ms IS NOT NULL),
 CHECK((status IN ('SUCCESS','ERROR')) = (end_ms IS NOT NULL)));
CREATE INDEX aws_datasync_executions_task ON aws_datasync_executions(task_arn,seq);
CREATE INDEX aws_datasync_executions_region ON aws_datasync_executions(region,status,launch_ms);
CREATE TABLE aws_efs_mount_targets(
 id TEXT NOT NULL PRIMARY KEY, region TEXT NOT NULL,
 file_system TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 subnet TEXT NOT NULL, vpc TEXT NOT NULL, zone TEXT NOT NULL, ip TEXT NOT NULL,
 groups TEXT NOT NULL, seq INTEGER NOT NULL,
 UNIQUE(file_system, zone), UNIQUE(region, subnet, ip));
CREATE INDEX aws_efs_mount_targets_fs ON aws_efs_mount_targets(file_system, seq);
CREATE TABLE aws_efs_files(
 file_system TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 path TEXT NOT NULL, parent TEXT,
 uid INTEGER NOT NULL, gid INTEGER NOT NULL, mode INTEGER NOT NULL, modified TEXT NOT NULL,
 metered INTEGER NOT NULL GENERATED ALWAYS AS (2048 + max(4096, (coalesce(length(content), 0) + 4095) / 4096 * 4096)) STORED,
 content BLOB,
 PRIMARY KEY(file_system, path),
 FOREIGN KEY(file_system, parent) REFERENCES aws_efs_files(file_system, path));
CREATE INDEX aws_efs_files_parent ON aws_efs_files(file_system, parent, path);
CREATE TABLE aws_firehose_destinations (
 stream INTEGER PRIMARY KEY, arn TEXT NOT NULL UNIQUE REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 name TEXT NOT NULL, region TEXT NOT NULL, role TEXT NOT NULL, bucket TEXT NOT NULL, prefix TEXT NOT NULL,
 role_id TEXT NOT NULL, bucket_created TEXT NOT NULL, size_bytes INTEGER NOT NULL, seconds INTEGER NOT NULL);
CREATE TABLE aws_firehose_bucket_bindings (
 stream INTEGER PRIMARY KEY REFERENCES aws_firehose_destinations(stream) ON DELETE CASCADE,
 generation TEXT NOT NULL CHECK(length(generation)=32));
CREATE TABLE aws_firehose_records (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT, stream INTEGER NOT NULL REFERENCES aws_firehose_destinations(stream) ON DELETE CASCADE,
 record_id TEXT NOT NULL UNIQUE, admitted INTEGER NOT NULL, payload BLOB NOT NULL);
CREATE INDEX aws_firehose_records_stream ON aws_firehose_records(stream,sequence);
CREATE TABLE aws_fsx_trees(
 id INTEGER PRIMARY KEY, owner TEXT NOT NULL, volume TEXT NOT NULL, UNIQUE(owner, volume));
CREATE TABLE aws_fsx_files(
 tree INTEGER NOT NULL REFERENCES aws_fsx_trees(id) ON DELETE CASCADE, id INTEGER NOT NULL,
 parent INTEGER NOT NULL, name BLOB NOT NULL, kind INTEGER NOT NULL, size INTEGER NOT NULL,
 mode INTEGER NOT NULL, uid INTEGER NOT NULL, gid INTEGER NOT NULL,
 atime INTEGER NOT NULL, mtime INTEGER NOT NULL, ctime INTEGER NOT NULL, verifier BLOB,
 PRIMARY KEY(tree, id), UNIQUE(tree, parent, name)) WITHOUT ROWID;
CREATE INDEX aws_fsx_folders ON aws_fsx_files(tree, parent) WHERE kind=2;
CREATE TABLE aws_fsx_blocks(id INTEGER PRIMARY KEY, cost INTEGER NOT NULL, data BLOB NOT NULL);
CREATE TABLE aws_fsx_extents(
 tree INTEGER NOT NULL, file INTEGER NOT NULL, place INTEGER NOT NULL, block INTEGER NOT NULL REFERENCES aws_fsx_blocks(id),
 PRIMARY KEY(tree, file, place), FOREIGN KEY(tree, file) REFERENCES aws_fsx_files(tree, id) ON DELETE CASCADE) WITHOUT ROWID;
CREATE INDEX aws_fsx_extents_block ON aws_fsx_extents(block);
CREATE TABLE aws_fsx_usage(
 one INTEGER PRIMARY KEY CHECK(one=1), bytes INTEGER NOT NULL, records INTEGER NOT NULL, next INTEGER NOT NULL);
CREATE TRIGGER aws_fsx_owner_deleted AFTER DELETE ON aws_catalog_resources WHEN OLD.service='fsx'
 BEGIN DELETE FROM aws_fsx_trees WHERE owner=OLD.id; END;
CREATE TRIGGER aws_fsx_file_made AFTER INSERT ON aws_fsx_files
 BEGIN UPDATE aws_fsx_usage SET records=records+1; END;
CREATE TRIGGER aws_fsx_file_deleted AFTER DELETE ON aws_fsx_files
 BEGIN UPDATE aws_fsx_usage SET records=records-1; END;
CREATE TRIGGER aws_fsx_extent_made AFTER INSERT ON aws_fsx_extents
 BEGIN UPDATE aws_fsx_usage SET records=records+1; END;
CREATE TRIGGER aws_fsx_extent_deleted AFTER DELETE ON aws_fsx_extents
 BEGIN UPDATE aws_fsx_usage SET records=records-1;
 DELETE FROM aws_fsx_blocks WHERE id=OLD.block AND NOT EXISTS(SELECT 1 FROM aws_fsx_extents WHERE block=OLD.block); END;
CREATE TRIGGER aws_fsx_extent_changed AFTER UPDATE ON aws_fsx_extents
 BEGIN DELETE FROM aws_fsx_blocks WHERE id=OLD.block AND NOT EXISTS(SELECT 1 FROM aws_fsx_extents WHERE block=OLD.block); END;
CREATE TRIGGER aws_fsx_block_made AFTER INSERT ON aws_fsx_blocks
 BEGIN UPDATE aws_fsx_usage SET bytes=bytes+NEW.cost; END;
CREATE TRIGGER aws_fsx_block_deleted AFTER DELETE ON aws_fsx_blocks
 BEGIN UPDATE aws_fsx_usage SET bytes=bytes-OLD.cost; END;
CREATE TABLE aws_glacier_archives(
 id TEXT PRIMARY KEY, vault TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 region TEXT NOT NULL, seq INTEGER NOT NULL, description TEXT NOT NULL, created TEXT NOT NULL,
 size INTEGER NOT NULL CHECK(size > 0 AND size = length(body)), tree_hash TEXT NOT NULL, body BLOB NOT NULL);
CREATE INDEX aws_glacier_archives_vault ON aws_glacier_archives(vault, seq);
CREATE TABLE aws_glacier_jobs(
 id TEXT PRIMARY KEY, vault TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, seq INTEGER NOT NULL, action TEXT NOT NULL CHECK(action IN ('ArchiveRetrieval','InventoryRetrieval')),
 description TEXT NOT NULL, tier TEXT NOT NULL, archive TEXT NOT NULL, archive_description TEXT NOT NULL,
 archive_size INTEGER NOT NULL, archive_hash TEXT NOT NULL, range_start INTEGER NOT NULL, range_end INTEGER NOT NULL,
 range_hash TEXT NOT NULL, created_ms INTEGER NOT NULL, completes_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
 output BLOB NOT NULL);
CREATE INDEX aws_glacier_jobs_vault ON aws_glacier_jobs(vault, seq);
CREATE TABLE aws_glacier_vault_writes(vault TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE);
CREATE TABLE aws_mq_revisions(config TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, revision INTEGER NOT NULL, description TEXT NOT NULL, data TEXT NOT NULL, created TEXT NOT NULL, PRIMARY KEY(config,revision));
CREATE TABLE aws_mq_users(id INTEGER PRIMARY KEY AUTOINCREMENT, broker TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, username TEXT NOT NULL, console INTEGER NOT NULL, groups TEXT NOT NULL, UNIQUE(broker,username));
CREATE TABLE aws_ng_graphs(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, name TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('CREATING','AVAILABLE','UPDATING','RESETTING','SNAPSHOTTING','STARTING','STOPPING','STOPPED')),
 changed_ms INTEGER NOT NULL, memory INTEGER NOT NULL CHECK(memory BETWEEN 16 AND 24576),
 public INTEGER NOT NULL CHECK(public IN (0,1)), replicas INTEGER NOT NULL CHECK(replicas BETWEEN 0 AND 2),
 dimension INTEGER CHECK(dimension IS NULL OR dimension BETWEEN 1 AND 65536),
 protection INTEGER NOT NULL CHECK(protection IN (0,1)), source_snapshot TEXT,
 tags TEXT NOT NULL, created_ms INTEGER NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(region,id), UNIQUE(region,name));
CREATE TABLE aws_ng_snapshots(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, name TEXT NOT NULL,
 source_graph TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('CREATING','AVAILABLE')),
 changed_ms INTEGER NOT NULL, memory INTEGER NOT NULL CHECK(memory BETWEEN 16 AND 24576),
 dimension INTEGER CHECK(dimension IS NULL OR dimension BETWEEN 1 AND 65536),
 tags TEXT NOT NULL, created_ms INTEGER NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(region,id), UNIQUE(region,name));
CREATE TABLE aws_redshift_data_statements(
		id TEXT NOT NULL PRIMARY KEY, region TEXT NOT NULL, principal TEXT NOT NULL,
		cluster TEXT NOT NULL, database TEXT NOT NULL, db_user TEXT NOT NULL,
		statement_name TEXT, query TEXT NOT NULL,
		status TEXT NOT NULL CHECK(status IN ('FINISHED','FAILED')),
		error TEXT, result TEXT, result_rows INTEGER NOT NULL,
		created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
		client_token TEXT, fingerprint TEXT NOT NULL, workgroup_arn TEXT NOT NULL DEFAULT '', workgroup TEXT NOT NULL DEFAULT '' CHECK((workgroup='') = (cluster<>'')),
		CHECK((status='FINISHED') = (result IS NOT NULL)),
		CHECK((status='FAILED') = (error IS NOT NULL)));
CREATE UNIQUE INDEX aws_redshift_data_tokens ON aws_redshift_data_statements(region, principal, client_token) WHERE client_token IS NOT NULL;
CREATE INDEX aws_redshift_data_listing ON aws_redshift_data_statements(region, principal, created_ms);
CREATE TABLE aws_storagegateway_activation_keys(
 activation_key TEXT PRIMARY KEY,
 region TEXT NOT NULL,
 issued_ms INTEGER NOT NULL);
CREATE TABLE aws_storagegateway_barcodes(
 region TEXT NOT NULL,
 barcode TEXT NOT NULL,
 PRIMARY KEY(region, barcode));
CREATE TABLE aws_storagegateway_tokens(
 region TEXT NOT NULL,
 operation TEXT NOT NULL,
 token TEXT NOT NULL,
 fingerprint TEXT NOT NULL,
 result TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 PRIMARY KEY(region, operation, token));
CREATE TABLE aws_storagegateway_files(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL,
 parent INTEGER REFERENCES aws_storagegateway_files(id) ON DELETE CASCADE, name TEXT NOT NULL,
 verifier BLOB, names INTEGER, changed INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX aws_storagegateway_files_name ON aws_storagegateway_files(owner, coalesce(parent, 0), name);
CREATE INDEX aws_storagegateway_files_parent ON aws_storagegateway_files(parent);
CREATE TRIGGER aws_storagegateway_files_owner AFTER DELETE ON aws_catalog_resources WHEN OLD.service='storagegateway'
BEGIN DELETE FROM aws_storagegateway_files WHERE owner=OLD.seq; END;
CREATE TABLE aws_agentcore_runtimes(
 region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, seq INTEGER NOT NULL,
 latest INTEGER NOT NULL CHECK(latest >= 1), created_ms INTEGER NOT NULL,
 identity_arn TEXT NOT NULL, tags TEXT NOT NULL,
 PRIMARY KEY(region, id), UNIQUE(region, name));
CREATE TABLE aws_agentcore_versions(
 region TEXT NOT NULL, runtime TEXT NOT NULL, version INTEGER NOT NULL CHECK(version >= 1),
 config TEXT NOT NULL, pending TEXT NOT NULL CHECK(pending IN ('CREATING','UPDATING')),
 changed_ms INTEGER NOT NULL,
 PRIMARY KEY(region, runtime, version),
 FOREIGN KEY(region, runtime) REFERENCES aws_agentcore_runtimes(region, id) ON DELETE CASCADE);
CREATE TABLE aws_agentcore_endpoints(
 region TEXT NOT NULL, runtime TEXT NOT NULL, name TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL,
 description TEXT, target INTEGER NOT NULL, live INTEGER,
 pending TEXT NOT NULL CHECK(pending IN ('CREATING','UPDATING')),
 changed_ms INTEGER NOT NULL, created_ms INTEGER NOT NULL, tags TEXT NOT NULL,
 PRIMARY KEY(region, runtime, name),
 FOREIGN KEY(region, runtime) REFERENCES aws_agentcore_runtimes(region, id) ON DELETE CASCADE);
CREATE TABLE aws_agentcore_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, response TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region, operation, token));
CREATE TABLE aws_agentcore_code(
 region TEXT NOT NULL, runtime TEXT NOT NULL, version INTEGER NOT NULL,
 bundle BLOB, problem TEXT NOT NULL CHECK((bundle IS NULL) = (problem <> '')),
 PRIMARY KEY(region, runtime, version),
 FOREIGN KEY(region, runtime, version) REFERENCES aws_agentcore_versions(region, runtime, version) ON DELETE CASCADE);
CREATE TABLE aws_agentcore_sessions(
 region TEXT NOT NULL, runtime TEXT NOT NULL, endpoint TEXT NOT NULL, id TEXT NOT NULL,
 version INTEGER NOT NULL, generation TEXT NOT NULL UNIQUE, idle_ms INTEGER NOT NULL,
 until_ms INTEGER NOT NULL, ends_ms INTEGER NOT NULL CHECK(until_ms <= ends_ms),
 PRIMARY KEY(region, runtime, endpoint, id),
 FOREIGN KEY(region, runtime, endpoint) REFERENCES aws_agentcore_endpoints(region, runtime, name) ON DELETE CASCADE);
CREATE TABLE comprehend_classifier_models(
 arn TEXT NOT NULL, seq INTEGER NOT NULL, model TEXT NOT NULL, PRIMARY KEY(arn, seq));
CREATE TRIGGER comprehend_classifier_models_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='comprehend' AND OLD.kind='documentClassifier'
 BEGIN DELETE FROM comprehend_classifier_models WHERE arn=OLD.arn AND seq=OLD.seq; END;
CREATE TABLE aws_comprehendmedical_jobs(
 region TEXT NOT NULL,
 job_type TEXT NOT NULL CHECK(job_type IN ('EntitiesDetectionV2','PHIDetection','ICD10CMInference','RxNormInference','SNOMEDCTInference')),
 job_id TEXT NOT NULL CHECK(length(job_id)=32),
 seq INTEGER NOT NULL UNIQUE,
 name TEXT,
 status TEXT NOT NULL CHECK(status IN ('SUBMITTED','IN_PROGRESS','COMPLETED','PARTIAL_SUCCESS','FAILED','STOP_REQUESTED','STOPPED')),
 message TEXT NOT NULL,
 submit_ms INTEGER NOT NULL, end_ms INTEGER,
 input_bucket TEXT NOT NULL, input_key TEXT, output_bucket TEXT NOT NULL, output_key TEXT,
 role TEXT NOT NULL, kms_key TEXT, language TEXT NOT NULL,
 token TEXT, fingerprint TEXT NOT NULL, output_directory TEXT, model_version TEXT,
 PRIMARY KEY(region, job_type, job_id),
 UNIQUE(region, job_type, token));
CREATE INDEX aws_comprehendmedical_jobs_list ON aws_comprehendmedical_jobs(region, job_type, seq);
CREATE TABLE aws_kendra_documents(
 index_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL CHECK(length(CAST(id AS BLOB)) BETWEEN 1 AND 8192),
 title TEXT,
 content TEXT NOT NULL,
 bytes INTEGER NOT NULL CHECK(bytes >= 0),
 seq INTEGER NOT NULL,
 indexed_ms INTEGER NOT NULL,
 PRIMARY KEY(index_arn, id));
CREATE INDEX aws_kendra_documents_seq ON aws_kendra_documents(index_arn, seq);
CREATE TABLE aws_lex_elements(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, locale TEXT NOT NULL, kind TEXT NOT NULL, id TEXT NOT NULL,
	intent_id TEXT NOT NULL, name TEXT NOT NULL, doc TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
	PRIMARY KEY(region, bot_id, locale, kind, id),
	UNIQUE(region, bot_id, locale, kind, intent_id, name));
CREATE TABLE aws_lex_builds(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, locale TEXT NOT NULL, definition TEXT NOT NULL,
	PRIMARY KEY(region, bot_id, locale));
CREATE TABLE aws_lex_versions(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, version INTEGER NOT NULL, doc TEXT NOT NULL, created_ms INTEGER NOT NULL,
	PRIMARY KEY(region, bot_id, version));
CREATE TABLE aws_lex_version_counters(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, last INTEGER NOT NULL, PRIMARY KEY(region, bot_id));
CREATE TABLE aws_lex_sessions(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, alias_id TEXT NOT NULL, locale TEXT NOT NULL, session_id TEXT NOT NULL,
	state TEXT NOT NULL, touched_ms INTEGER NOT NULL,
	PRIMARY KEY(region, bot_id, alias_id, locale, session_id));
CREATE TABLE aws_polly_lexicons(
	region TEXT NOT NULL, name TEXT NOT NULL, content TEXT NOT NULL,
	alphabet TEXT NOT NULL, language TEXT NOT NULL,
	lexemes INTEGER NOT NULL, size INTEGER NOT NULL, modified_ms INTEGER NOT NULL,
	PRIMARY KEY(region, name));
CREATE TABLE aws_rekognition_media(
 sha256 TEXT PRIMARY KEY, document TEXT NOT NULL);
CREATE TABLE aws_rekognition_face_searches(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
 created_ms INTEGER NOT NULL, document TEXT NOT NULL);
CREATE INDEX aws_rekognition_face_searches_created ON aws_rekognition_face_searches(created_ms);
CREATE UNIQUE INDEX aws_rekognition_face_searches_token ON aws_rekognition_face_searches(region, token) WHERE token<>'';
CREATE TABLE aws_sagemaker_work(
 accepted INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL,
 resource TEXT NOT NULL UNIQUE REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED);
CREATE TABLE aws_sagemaker_loaded(
 endpoint TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 variant TEXT NOT NULL, weight REAL NOT NULL, model TEXT NOT NULL, PRIMARY KEY(endpoint, variant));
CREATE TABLE aws_appstream_fleet_stacks(
 fleet TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 stack TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 PRIMARY KEY(fleet, stack));
CREATE INDEX aws_appstream_fleet_stacks_stack ON aws_appstream_fleet_stacks(stack);
CREATE TABLE aws_appstream_users(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, name TEXT NOT NULL, first TEXT, last TEXT,
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)), created TEXT NOT NULL,
 UNIQUE(region, name));
CREATE TABLE aws_appstream_user_stacks(
 user INTEGER NOT NULL REFERENCES aws_appstream_users(seq) ON DELETE CASCADE,
 stack TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 PRIMARY KEY(user, stack));
CREATE INDEX aws_appstream_user_stacks_stack ON aws_appstream_user_stacks(stack);
CREATE TABLE aws_gamelift_computes(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, fleet_id TEXT NOT NULL, name TEXT NOT NULL,
 location TEXT NOT NULL, ip TEXT NOT NULL, dns TEXT NOT NULL, certificate TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 UNIQUE(region, fleet_id, name));
CREATE TABLE aws_gamelift_processes(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 compute INTEGER NOT NULL REFERENCES aws_gamelift_computes(seq),
 process_id TEXT NOT NULL, port INTEGER NOT NULL,
 UNIQUE(compute, process_id));
CREATE TABLE aws_gamelift_sessions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, fleet_id TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL,
 process INTEGER UNIQUE REFERENCES aws_gamelift_processes(seq),
 request TEXT NOT NULL, document TEXT NOT NULL, connection TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL, terminating_ms INTEGER, ended_ms INTEGER,
 UNIQUE(region, fleet_id, id), CHECK((process IS NULL) = (ended_ms IS NOT NULL)));
CREATE TABLE aws_gamelift_player_sessions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 session INTEGER NOT NULL REFERENCES aws_gamelift_sessions(seq) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE, document TEXT NOT NULL,
 created_ms INTEGER NOT NULL, accepted_ms INTEGER, ended_ms INTEGER,
 CHECK(ended_ms IS NULL OR accepted_ms IS NOT NULL));
CREATE INDEX aws_gamelift_player_sessions_session ON aws_gamelift_player_sessions(session);
CREATE TABLE aws_gg_components(
 region TEXT NOT NULL, name TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, tags TEXT NOT NULL,
 PRIMARY KEY(region,name));
CREATE TABLE aws_gg_component_versions(
 region TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL,
 format TEXT NOT NULL CHECK(format IN ('JSON','YAML')),
 recipe_json BLOB NOT NULL, recipe_yaml BLOB NOT NULL,
 description TEXT, publisher TEXT, platforms TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,name,version),
 FOREIGN KEY(region,name) REFERENCES aws_gg_components(region,name) ON DELETE CASCADE);
CREATE TABLE aws_gg_deployments(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, target TEXT NOT NULL,
 revision INTEGER NOT NULL, name TEXT,
 status TEXT NOT NULL CHECK(status IN ('ACTIVE','CANCELED')),
 components TEXT NOT NULL, policies TEXT, job TEXT, tags TEXT NOT NULL, created_ms INTEGER NOT NULL, modified_ms INTEGER,
 PRIMARY KEY(region,id));
CREATE INDEX aws_gg_deployments_target ON aws_gg_deployments(region,target,seq);
CREATE TABLE aws_gg_targets(
 region TEXT NOT NULL, target TEXT NOT NULL, revisions INTEGER NOT NULL, PRIMARY KEY(region,target));
CREATE TABLE aws_gg_connectivity(
 region TEXT NOT NULL, thing TEXT NOT NULL, info TEXT NOT NULL, version TEXT NOT NULL,
 PRIMARY KEY(region,thing));
CREATE TABLE aws_gg_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
 result TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(region,operation,token));
CREATE TABLE aws_gg_core_devices(
 region TEXT NOT NULL, thing TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 document TEXT NOT NULL, tags TEXT NOT NULL, reported_ms INTEGER NOT NULL,
 PRIMARY KEY(region,thing));
CREATE TABLE aws_gg_installed_components(
 region TEXT NOT NULL, thing TEXT NOT NULL, name TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 document TEXT NOT NULL, changed_ms INTEGER NOT NULL,
 PRIMARY KEY(region,thing,name),
 FOREIGN KEY(region,thing) REFERENCES aws_gg_core_devices(region,thing) ON DELETE CASCADE);
CREATE TABLE aws_iot_group_members(
	region TEXT NOT NULL, group_id TEXT NOT NULL, thing_id TEXT NOT NULL,
	PRIMARY KEY(region, group_id, thing_id));
CREATE TABLE aws_iot_jobs(
	region TEXT NOT NULL, job_id TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('IN_PROGRESS','CANCELED')),
	force_canceled INTEGER NOT NULL CHECK(force_canceled IN (0,1)),
	targets TEXT NOT NULL, document TEXT NOT NULL, description TEXT,
	reason_code TEXT, comment TEXT,
	created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
	PRIMARY KEY(region, job_id));
CREATE TABLE aws_iot_job_executions(
	region TEXT NOT NULL, job_id TEXT NOT NULL, thing_name TEXT NOT NULL, thing_id TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('QUEUED','IN_PROGRESS','SUCCEEDED','FAILED','REJECTED','CANCELED')),
	force_canceled INTEGER NOT NULL CHECK(force_canceled IN (0,1)),
	details TEXT, queued_ms INTEGER NOT NULL, started_ms INTEGER, updated_ms INTEGER NOT NULL,
	version INTEGER NOT NULL CHECK(version >= 1),
	PRIMARY KEY(region, job_id, thing_name),
	FOREIGN KEY(region, job_id) REFERENCES aws_iot_jobs(region, job_id) ON DELETE CASCADE);
CREATE INDEX aws_iot_job_executions_thing ON aws_iot_job_executions(region, thing_id, queued_ms);
CREATE TABLE aws_iot_certificates(
 region TEXT NOT NULL, id TEXT NOT NULL CHECK(length(id)=64), status TEXT NOT NULL, mode TEXT NOT NULL,
 pem TEXT NOT NULL, not_before INTEGER NOT NULL, not_after INTEGER NOT NULL,
 created INTEGER NOT NULL, updated INTEGER NOT NULL, generation TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,id));
CREATE TABLE aws_iot_policy_targets(
 region TEXT NOT NULL, policy TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 certificate TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,policy,certificate),
 FOREIGN KEY(region,certificate) REFERENCES aws_iot_certificates(region,id) ON DELETE CASCADE);
CREATE INDEX aws_iot_policy_targets_cert ON aws_iot_policy_targets(region,certificate);
CREATE TABLE aws_iot_thing_principals(
 region TEXT NOT NULL, thing TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 certificate TEXT NOT NULL, exclusive INTEGER NOT NULL CHECK(exclusive IN (0,1)), seq INTEGER NOT NULL,
 PRIMARY KEY(region,thing,certificate),
 FOREIGN KEY(region,certificate) REFERENCES aws_iot_certificates(region,id) ON DELETE CASCADE);
CREATE INDEX aws_iot_thing_principals_cert ON aws_iot_thing_principals(region,certificate);
CREATE TABLE aws_iot_profile_targets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL,
 profile TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 target TEXT NOT NULL, thing_group TEXT REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 UNIQUE(profile,target), CHECK(thing_group IS NULL OR thing_group=target));
CREATE INDEX aws_iot_profile_targets_group ON aws_iot_profile_targets(thing_group);
CREATE TABLE aws_iot_behavior_states(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, profile TEXT NOT NULL, target TEXT NOT NULL,
 thing TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 group_id TEXT, thing_id TEXT NOT NULL, behavior TEXT NOT NULL, definition TEXT NOT NULL,
 breaches INTEGER NOT NULL, clears INTEGER NOT NULL, violation TEXT NOT NULL,
 started INTEGER NOT NULL, last INTEGER NOT NULL, value TEXT NOT NULL,
 UNIQUE(profile,behavior,thing),
 FOREIGN KEY(profile,target) REFERENCES aws_iot_profile_targets(profile,target) ON DELETE CASCADE,
 FOREIGN KEY(region,group_id,thing_id) REFERENCES aws_iot_group_members(region,group_id,thing_id) ON DELETE CASCADE);
CREATE INDEX aws_iot_behavior_states_thing ON aws_iot_behavior_states(thing);
CREATE INDEX aws_iot_behavior_states_member ON aws_iot_behavior_states(region,group_id,thing_id);
CREATE TABLE aws_iot_violation_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('in-alarm','alarm-cleared')),
 thing TEXT NOT NULL, profile TEXT NOT NULL, definition TEXT NOT NULL, value TEXT NOT NULL, at INTEGER NOT NULL);
CREATE TABLE aws_iot_audit_tasks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL,
 started INTEGER NOT NULL, checks TEXT NOT NULL, findings INTEGER NOT NULL, UNIQUE(region,id));
CREATE TABLE aws_iot_audit_findings(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL, task TEXT NOT NULL,
 name TEXT NOT NULL, code TEXT NOT NULL, reason TEXT NOT NULL, resource TEXT NOT NULL, UNIQUE(region,id),
 FOREIGN KEY(region,task) REFERENCES aws_iot_audit_tasks(region,id) ON DELETE CASCADE);
CREATE INDEX aws_iot_audit_findings_task ON aws_iot_audit_findings(region,task);
CREATE TABLE aws_iot_rule_messages(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, rule TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, topic TEXT NOT NULL, payload BLOB NOT NULL, client TEXT NOT NULL, hops INTEGER NOT NULL,
 starts INTEGER NOT NULL DEFAULT 0);
CREATE INDEX aws_iot_rule_messages_rule ON aws_iot_rule_messages(rule);
CREATE TABLE aws_iot_rule_actions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, rule TEXT NOT NULL, topic TEXT NOT NULL, trace TEXT NOT NULL,
 action TEXT NOT NULL, resource TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('DELIVERED','FAILED','SKIPPED')),
 detail TEXT NOT NULL, at TEXT NOT NULL);
CREATE INDEX aws_iot_rule_actions_region ON aws_iot_rule_actions(region, seq);
CREATE TABLE aws_iot_rule_events(
 attempt INTEGER PRIMARY KEY, function TEXT NOT NULL, event BLOB NOT NULL, accepted INTEGER NOT NULL,
 runner INTEGER NOT NULL DEFAULT 0);
CREATE TABLE aws_iot_retained(
 region TEXT NOT NULL, topic TEXT NOT NULL, payload BLOB NOT NULL CHECK(length(payload) BETWEEN 1 AND 131072),
 qos INTEGER NOT NULL CHECK(qos IN (0,1)), updated INTEGER NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,topic));
CREATE TABLE aws_fleetwise_nodes(
	owner TEXT NOT NULL, fqn TEXT NOT NULL, kind TEXT NOT NULL, node TEXT NOT NULL,
	PRIMARY KEY(owner, fqn));
CREATE TABLE aws_fleetwise_model_nodes(
	owner TEXT NOT NULL, fqn TEXT NOT NULL, PRIMARY KEY(owner, fqn));
CREATE TABLE aws_fleetwise_decoders(
	owner TEXT NOT NULL, fqn TEXT NOT NULL, interface_id TEXT NOT NULL, decoder TEXT NOT NULL,
	PRIMARY KEY(owner, fqn));
CREATE TABLE aws_fleetwise_interfaces(
	owner TEXT NOT NULL, interface_id TEXT NOT NULL, interface TEXT NOT NULL,
	PRIMARY KEY(owner, interface_id));
CREATE TABLE aws_sitewise_links(child TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, parent TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, hierarchy TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE INDEX aws_sitewise_links_parent ON aws_sitewise_links(parent, hierarchy);
CREATE TABLE aws_sitewise_values(asset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, property TEXT NOT NULL, sec INTEGER NOT NULL, nanos INTEGER NOT NULL, quality TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(asset, property, sec, nanos, quality));
CREATE TABLE aws_iotwireless_uplinks(
 device_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, device_seq INTEGER NOT NULL, received_ms INTEGER NOT NULL,
 destination TEXT NOT NULL, expression_type TEXT NOT NULL, expression TEXT NOT NULL,
 payload TEXT NOT NULL);
CREATE TABLE aws_wsp_directories(
 region TEXT NOT NULL, id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('REGISTERING','DEREGISTERING')),
 changed INTEGER NOT NULL, doc TEXT NOT NULL CHECK(json_valid(doc)),
 PRIMARY KEY(region,id));
CREATE TABLE aws_wsp_images(
 region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state='PENDING'),
 changed INTEGER NOT NULL, doc TEXT NOT NULL CHECK(json_valid(doc)),
 PRIMARY KEY(region,id), UNIQUE(region,name));
CREATE TABLE aws_wsp_bundles(
 region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, image TEXT NOT NULL,
 doc TEXT NOT NULL CHECK(json_valid(doc)),
 PRIMARY KEY(region,id), UNIQUE(region,name),
 FOREIGN KEY(region,image) REFERENCES aws_wsp_images(region,id) ON DELETE RESTRICT);
CREATE TABLE aws_wsp_workspaces(
 region TEXT NOT NULL, id TEXT NOT NULL, directory TEXT NOT NULL, bundle TEXT NOT NULL,
 user TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('PENDING','STARTING','STOPPING','TERMINATING')),
 changed INTEGER NOT NULL, doc TEXT NOT NULL CHECK(json_valid(doc)),
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,directory) REFERENCES aws_wsp_directories(region,id) ON DELETE CASCADE,
 FOREIGN KEY(region,bundle) REFERENCES aws_wsp_bundles(region,id) ON DELETE CASCADE);
CREATE INDEX aws_wsp_workspaces_directory ON aws_wsp_workspaces(region,directory);
CREATE INDEX aws_wsp_workspaces_bundle ON aws_wsp_workspaces(region,bundle);
CREATE INDEX aws_wsp_bundles_image ON aws_wsp_bundles(region,image);
CREATE TABLE aws_ct_enabled_controls(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, control TEXT NOT NULL, target TEXT NOT NULL,
 parameters TEXT NOT NULL, allowed TEXT NOT NULL, last_operation TEXT NOT NULL,
 UNIQUE(region, control, target));
CREATE TABLE aws_ct_tags(
 arn TEXT NOT NULL REFERENCES aws_ct_enabled_controls(arn) ON DELETE CASCADE, key TEXT NOT NULL, value TEXT NOT NULL,
 PRIMARY KEY(arn, key));
CREATE TABLE aws_ct_operations(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, type TEXT NOT NULL, control TEXT NOT NULL,
 target TEXT NOT NULL, enabled_control TEXT NOT NULL, at_ms INTEGER NOT NULL);
CREATE INDEX aws_ct_operations_region ON aws_ct_operations(region, seq);
CREATE TABLE aws_ct_landing_zone_operations(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, type TEXT NOT NULL, failure TEXT NOT NULL, at_ms INTEGER NOT NULL);
CREATE INDEX aws_ct_landing_zone_operations_region ON aws_ct_landing_zone_operations(region, seq);
CREATE TABLE aws_ct_baseline_operations(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, type TEXT NOT NULL, failure TEXT NOT NULL, at_ms INTEGER NOT NULL);
CREATE INDEX aws_ct_baseline_operations_region ON aws_ct_baseline_operations(region, seq);
CREATE TABLE aws_conductor_plan_rules (
 plan TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 rule TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 PRIMARY KEY(plan, rule));
CREATE INDEX aws_conductor_rule_plans ON aws_conductor_plan_rules(rule,plan);
CREATE TRIGGER aws_conductor_attach AFTER INSERT ON aws_conductor_plan_rules BEGIN
 UPDATE aws_catalog_resources SET generation=generation+1,
 document=json_set(document,'$.Size',(SELECT count(*) FROM aws_conductor_plan_rules WHERE plan=NEW.plan)) WHERE arn=NEW.plan;
 UPDATE aws_catalog_resources SET generation=generation+1,
 document=json_set(document,'$.AssociatedPricingPlanCount',(SELECT count(*) FROM aws_conductor_plan_rules WHERE rule=NEW.rule)) WHERE arn=NEW.rule;
END;
CREATE TRIGGER aws_conductor_detach AFTER DELETE ON aws_conductor_plan_rules BEGIN
 UPDATE aws_catalog_resources SET generation=generation+1,
 document=json_set(document,'$.Size',(SELECT count(*) FROM aws_conductor_plan_rules WHERE plan=OLD.plan)) WHERE arn=OLD.plan;
 UPDATE aws_catalog_resources SET generation=generation+1,
 document=json_set(document,'$.AssociatedPricingPlanCount',(SELECT count(*) FROM aws_conductor_plan_rules WHERE rule=OLD.rule)) WHERE arn=OLD.rule;
END;
CREATE TABLE aws_conductor_groups (
 arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 plan TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 org TEXT NOT NULL, primary_account TEXT NOT NULL);
CREATE TABLE aws_conductor_accounts (
 group_arn TEXT NOT NULL REFERENCES aws_conductor_groups(arn) ON DELETE CASCADE,
 org TEXT NOT NULL, account TEXT NOT NULL, generation TEXT NOT NULL,
 PRIMARY KEY(org,account,generation));
CREATE INDEX aws_conductor_group_members ON aws_conductor_accounts(group_arn);
CREATE TABLE aws_conductor_observations (
 day INTEGER NOT NULL, start_event INTEGER NOT NULL, end_event INTEGER NOT NULL,
 observed INTEGER NOT NULL, micros INTEGER NOT NULL CHECK(micros >= 0),
 PRIMARY KEY(day,start_event,end_event));
CREATE TABLE aws_conductor_charges (
 arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 group_arn TEXT NOT NULL REFERENCES aws_conductor_groups(arn) ON DELETE RESTRICT,
 account TEXT NOT NULL, generation TEXT NOT NULL, period TEXT NOT NULL,
 micros INTEGER NOT NULL CHECK(micros BETWEEN -1000000000000 AND 1000000000000));
CREATE INDEX aws_conductor_group_charges ON aws_conductor_charges(group_arn,period);
CREATE TABLE aws_budget_runtime(
 budget_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 budget_seq INTEGER NOT NULL, document TEXT NOT NULL);
CREATE TABLE aws_chatbot_deliveries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 config_arn TEXT NOT NULL,
 message_id TEXT NOT NULL,
 topic_arn TEXT NOT NULL,
 subject TEXT NOT NULL,
 message TEXT NOT NULL,
 published REAL NOT NULL,
 UNIQUE(config_arn, message_id));
CREATE TABLE aws_chatbot_sink_state(
 config_arn TEXT PRIMARY KEY,
 dropped INTEGER NOT NULL CHECK(dropped > 0));
CREATE TRIGGER aws_chatbot_deliveries_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='chatbot'
 BEGIN DELETE FROM aws_chatbot_deliveries WHERE config_arn=OLD.arn; DELETE FROM aws_chatbot_sink_state WHERE config_arn=OLD.arn; END;
CREATE TABLE aws_chatbot_associations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 config_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 action_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 UNIQUE(config_arn, action_arn));
CREATE TABLE aws_cloud9_memberships(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	environment_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	user_arn TEXT NOT NULL, user_id TEXT NOT NULL, permission TEXT NOT NULL CHECK(permission IN ('owner','read-write','read-only')),
	UNIQUE(environment_arn,user_arn));
CREATE UNIQUE INDEX aws_cloud9_single_owner ON aws_cloud9_memberships(environment_arn) WHERE permission='owner';
CREATE TABLE aws_cloud9_cursor_key(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
CREATE TABLE aws_license_manager_associations(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL,
 configuration TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 resource TEXT NOT NULL,
 resource_type TEXT NOT NULL CHECK(resource_type IN ('EC2_INSTANCE','EC2_AMI')),
 owner TEXT NOT NULL,
 scope TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 UNIQUE(region, configuration, resource));
CREATE INDEX aws_license_manager_by_resource ON aws_license_manager_associations(region, resource);
CREATE TABLE aws_resiliencehub_versions(
	app TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	identifier INTEGER NOT NULL CHECK(typeof(identifier) = 'integer' AND identifier >= 0),
	version_name TEXT,
	created_ms INTEGER NOT NULL CHECK(typeof(created_ms) = 'integer'),
	template TEXT NOT NULL CHECK(typeof(template) = 'text'),
	PRIMARY KEY(app, identifier));
CREATE TRIGGER aws_resiliencehub_app_assessments AFTER DELETE ON aws_catalog_resources
	WHEN old.service='resiliencehub' AND old.kind='app' BEGIN
	DELETE FROM aws_catalog_resources WHERE service='resiliencehub' AND kind='assessment' AND json_extract(document,'$.appArn')=old.arn; END;
CREATE TABLE aws_resource_explorer_defaults(
 region TEXT PRIMARY KEY, view_arn TEXT NOT NULL);
CREATE TABLE aws_sp_plans(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	offering TEXT NOT NULL,
	commitment TEXT NOT NULL,
	upfront TEXT NOT NULL,
	recurring TEXT NOT NULL,
	start_ms INTEGER NOT NULL,
	end_ms INTEGER NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('queued','active','queued-deleted','returned')),
	returned_ms INTEGER,
	tags TEXT NOT NULL);
CREATE TABLE aws_sp_tokens(
	operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
	result TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(operation, token));
CREATE TABLE aws_co_enrollment(
		region TEXT PRIMARY KEY, status TEXT NOT NULL, updated_ms INTEGER NOT NULL);
CREATE TABLE aws_tnb_package_content(
 arn TEXT PRIMARY KEY,
 region TEXT NOT NULL,
 archive BLOB NOT NULL,
 descriptor TEXT NOT NULL);
CREATE TABLE aws_ta_lifecycle(
	recommendation TEXT PRIMARY KEY,
	stage TEXT NOT NULL CHECK(stage IN ('pending_response','in_progress','dismissed','resolved')),
	reason TEXT CHECK(reason IS NULL OR length(reason) BETWEEN 10 AND 4096),
	reason_code TEXT CHECK(reason_code IS NULL OR reason_code IN ('non_critical_account','temporary_account','valid_business_case','other_methods_available','low_priority','not_applicable','other')),
	updated_ms INTEGER NOT NULL,
	resolved_ms INTEGER);
CREATE TABLE aws_ta_exclusions(
	recommendation TEXT NOT NULL,
	resource TEXT NOT NULL,
	excluded INTEGER NOT NULL CHECK(excluded IN (0,1)),
	updated_ms INTEGER NOT NULL,
	PRIMARY KEY(recommendation, resource));
CREATE TABLE aws_notifications_rules(
 arn TEXT PRIMARY KEY, config TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 source TEXT NOT NULL, event_type TEXT NOT NULL, pattern TEXT NOT NULL, regions TEXT NOT NULL,
 created TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE);
CREATE INDEX aws_notifications_rules_config ON aws_notifications_rules(config, seq);
CREATE TABLE aws_notifications_channels(
 config TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 channel TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, PRIMARY KEY(config, channel));
CREATE TABLE aws_notifications_events(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL,
 config TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 source TEXT NOT NULL, created_ms INTEGER NOT NULL, content TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE);
CREATE INDEX aws_notifications_events_region ON aws_notifications_events(region, seq);
CREATE TABLE aws_wa_lenses(arn TEXT PRIMARY KEY, region TEXT NOT NULL, spec TEXT NOT NULL, version TEXT NOT NULL, tags TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE aws_wa_reviews(workload TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, lens TEXT NOT NULL REFERENCES aws_wa_lenses(arn) ON DELETE RESTRICT, answers TEXT NOT NULL, updated TEXT NOT NULL, PRIMARY KEY(workload,lens));
CREATE INDEX aws_wa_by_lens ON aws_wa_reviews(lens);
CREATE TABLE aws_wa_detached_reviews(workload TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, lens TEXT NOT NULL REFERENCES aws_wa_lenses(arn) ON DELETE CASCADE, answers TEXT NOT NULL, updated TEXT NOT NULL, PRIMARY KEY(workload,lens));
CREATE INDEX aws_wa_detached_by_lens ON aws_wa_detached_reviews(lens);
CREATE TABLE aws_wa_milestones(workload TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, number INTEGER NOT NULL, name TEXT NOT NULL, recorded TEXT NOT NULL, snapshot TEXT NOT NULL, PRIMARY KEY(workload,number), UNIQUE(workload,name));
CREATE TABLE aws_wa_tokens(region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(region,operation,token));
CREATE TRIGGER aws_wa_delete_workload AFTER DELETE ON aws_catalog_resources WHEN OLD.service='wellarchitected' AND OLD.kind='workload' BEGIN
 DELETE FROM aws_wa_reviews WHERE workload=OLD.arn;
 DELETE FROM aws_wa_milestones WHERE workload=OLD.arn;
END;
CREATE TABLE aws_xray_traces(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, trace_id TEXT NOT NULL,
 epoch INTEGER NOT NULL, updated_ms INTEGER NOT NULL, UNIQUE(region, trace_id));
CREATE INDEX aws_xray_traces_epoch ON aws_xray_traces(region, epoch, seq);
CREATE INDEX aws_xray_traces_updated ON aws_xray_traces(region, updated_ms, seq);
CREATE TABLE aws_xray_segments(
 trace INTEGER NOT NULL REFERENCES aws_xray_traces(seq) ON DELETE CASCADE, id TEXT NOT NULL,
 document TEXT NOT NULL, bytes INTEGER NOT NULL, PRIMARY KEY(trace, id));
CREATE TABLE aws_forecast_data(
 dataset TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 bytes INTEGER NOT NULL CHECK(bytes >= 0), rows INTEGER NOT NULL CHECK(rows >= 0));
CREATE TABLE aws_forecast_objects(
 id INTEGER PRIMARY KEY, dataset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 job TEXT NOT NULL, format TEXT NOT NULL, data BLOB NOT NULL);
CREATE INDEX aws_forecast_objects_dataset ON aws_forecast_objects(dataset, id);
CREATE TABLE aws_forecast_values(
 owner TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 item TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(owner, item));
CREATE TABLE aws_personalize_interactions(
	dataset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	seq INTEGER NOT NULL, user_id TEXT NOT NULL, item_id TEXT NOT NULL,
	event_type TEXT, ts INTEGER NOT NULL,
	PRIMARY KEY(dataset, seq));
CREATE TABLE aws_personalize_rankings(
	version TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	rank INTEGER NOT NULL CHECK(rank BETWEEN 1 AND 500), item_id TEXT NOT NULL,
	users INTEGER NOT NULL CHECK(users > 0),
	PRIMARY KEY(version, rank));
CREATE TABLE aws_codeguru_aggregates(
 group_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 start_ms INTEGER NOT NULL CHECK(start_ms % 300000 = 0),
 callgraph TEXT NOT NULL, nodes INTEGER NOT NULL CHECK(nodes BETWEEN 1 AND 20000), profiles INTEGER NOT NULL CHECK(profiles >= 1),
 PRIMARY KEY(group_arn, start_ms));
CREATE TABLE aws_codeguru_profile_tokens(
 group_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 token TEXT NOT NULL, digest TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(group_arn, token));
CREATE TABLE aws_codeguru_agent_status(
 group_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 orchestrated TEXT, reported TEXT);
CREATE TABLE aws_codeguru_page_key(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
CREATE TABLE aws_m2_application_versions(
	application_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	version INTEGER NOT NULL CHECK(version >= 1),
	created TEXT NOT NULL,
	content TEXT NOT NULL CHECK(length(content) >= 1),
	description TEXT,
	PRIMARY KEY(application_arn, version));
CREATE TABLE aws_m2_sources(
	application_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	version INTEGER NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('jcl','program','copy')), name TEXT NOT NULL, source TEXT NOT NULL,
	PRIMARY KEY(application_arn, version, kind, name));
CREATE TABLE aws_m2_data_sets(
	application_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, name TEXT NOT NULL,
	length INTEGER NOT NULL CHECK(length >= 1), data BLOB NOT NULL,
	created TEXT NOT NULL, updated TEXT NOT NULL, referenced TEXT NOT NULL,
	PRIMARY KEY(application_arn, name));
CREATE TABLE aws_m2_history(
	seq INTEGER PRIMARY KEY AUTOINCREMENT, application_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	kind TEXT NOT NULL CHECK(kind IN ('deployment','import','export','job')), id TEXT NOT NULL UNIQUE,
	token TEXT NOT NULL, fingerprint TEXT NOT NULL, created INTEGER NOT NULL,
	name TEXT NOT NULL, status TEXT NOT NULL, work TEXT NOT NULL, document TEXT NOT NULL);
CREATE INDEX aws_m2_history_entries ON aws_m2_history(application_arn, kind, seq);
CREATE TABLE aws_transfer_host_keys(
 server TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0));
CREATE TABLE aws_mediaconvert_work(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 job TEXT NOT NULL UNIQUE REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 region TEXT NOT NULL, queue TEXT NOT NULL, priority INTEGER NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0, plan TEXT NOT NULL);
CREATE INDEX aws_mediaconvert_work_queue ON aws_mediaconvert_work(queue);
CREATE TABLE aws_mediapackage_channels(owner INTEGER PRIMARY KEY, renditions INTEGER NOT NULL, received_ms INTEGER NOT NULL);
CREATE TABLE aws_mediapackage_playlists(
	owner INTEGER NOT NULL, name TEXT NOT NULL, number INTEGER NOT NULL, state TEXT NOT NULL,
	PRIMARY KEY(owner,name), UNIQUE(owner,number)) WITHOUT ROWID;
CREATE TABLE aws_mediapackage_segments(
	id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, name TEXT NOT NULL, length INTEGER NOT NULL, size INTEGER NOT NULL,
	received_ms INTEGER NOT NULL, digest BLOB NOT NULL, video INTEGER NOT NULL,
	rendition INTEGER, number INTEGER, source INTEGER, duration REAL, at_ms INTEGER, clock REAL, breaks INTEGER, markers TEXT);
CREATE TABLE aws_mediapackage_parts(id INTEGER PRIMARY KEY, content BLOB NOT NULL);
CREATE INDEX aws_mediapackage_segment_names ON aws_mediapackage_segments(owner,name);
CREATE INDEX aws_mediapackage_segment_sizes ON aws_mediapackage_segments(owner,size);
CREATE INDEX aws_mediapackage_segment_unlisted ON aws_mediapackage_segments(owner,received_ms) WHERE rendition IS NULL;
CREATE UNIQUE INDEX aws_mediapackage_segment_numbers ON aws_mediapackage_segments(owner,rendition,number) WHERE rendition IS NOT NULL;
CREATE TRIGGER aws_mediapackage_content AFTER DELETE ON aws_mediapackage_segments
BEGIN DELETE FROM aws_mediapackage_parts WHERE id>=OLD.id*256 AND id<OLD.id*256+256; END;
CREATE TRIGGER aws_mediapackage_owner AFTER DELETE ON aws_catalog_resources WHEN OLD.service='mediapackage'
BEGIN
	DELETE FROM aws_mediapackage_channels WHERE owner=OLD.seq;
	DELETE FROM aws_mediapackage_playlists WHERE owner=OLD.seq;
	DELETE FROM aws_mediapackage_segments WHERE owner=OLD.seq;
END;
CREATE TABLE aws_mediatailor_sessions(
	region TEXT NOT NULL, id TEXT NOT NULL, config TEXT NOT NULL, config_seq INTEGER NOT NULL,
	asset TEXT NOT NULL, mode TEXT NOT NULL CHECK(mode IN ('server','client')),
	variants TEXT NOT NULL, created_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
	PRIMARY KEY(region, id));
CREATE TABLE aws_appflow_executions(
 flow TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 seq INTEGER NOT NULL CHECK(seq>=1),
 id TEXT NOT NULL UNIQUE,
 token TEXT,
 started TEXT NOT NULL,
 objects INTEGER NOT NULL CHECK(objects>=0),
 bytes INTEGER NOT NULL CHECK(bytes>=0),
 PRIMARY KEY(flow,seq));
CREATE UNIQUE INDEX aws_appflow_execution_token ON aws_appflow_executions(flow,token) WHERE token IS NOT NULL;
CREATE TABLE aws_cleanrooms_members(
 collaboration TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 account TEXT NOT NULL, ord INTEGER NOT NULL, display_name TEXT NOT NULL,
 abilities TEXT NOT NULL, payment TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('INVITED','ACTIVE')), membership TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 PRIMARY KEY(collaboration, account), UNIQUE(collaboration, ord));
CREATE TABLE aws_cleanrooms_rules(
 configured_table TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 type TEXT NOT NULL CHECK(type='AGGREGATION'), policy TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL);
CREATE TABLE aws_cleanrooms_queries(
 id TEXT PRIMARY KEY, membership TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 seq INTEGER NOT NULL UNIQUE, status TEXT NOT NULL CHECK(status IN ('SUCCESS','FAILED')),
 document TEXT NOT NULL, created_ms INTEGER NOT NULL);
CREATE INDEX aws_cleanrooms_queries_membership ON aws_cleanrooms_queries(membership, seq);
CREATE TABLE aws_cloudsearch_fields(
	region TEXT NOT NULL, domain_seq INTEGER NOT NULL, name TEXT NOT NULL,
	pending TEXT, deployed TEXT, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
	version INTEGER NOT NULL, PRIMARY KEY(region, domain_seq, name));
CREATE TABLE aws_cloudsearch_indexed(
	region TEXT NOT NULL, domain_seq INTEGER NOT NULL, indexed_ms INTEGER NOT NULL,
	PRIMARY KEY(region, domain_seq));
CREATE TABLE aws_cloudsearch_documents(
	region TEXT NOT NULL, domain_seq INTEGER NOT NULL, id TEXT NOT NULL, fields TEXT NOT NULL,
	PRIMARY KEY(region, domain_seq, id));
CREATE TRIGGER aws_cloudsearch_domain_removed AFTER DELETE ON aws_catalog_resources
WHEN old.service='cloudsearch' AND old.kind='domain'
BEGIN
	DELETE FROM aws_cloudsearch_fields WHERE region=old.region AND domain_seq=old.seq;
	DELETE FROM aws_cloudsearch_indexed WHERE region=old.region AND domain_seq=old.seq;
	DELETE FROM aws_cloudsearch_documents WHERE region=old.region AND domain_seq=old.seq;
END;
CREATE TABLE aws_datazone_asset_types(
 domain TEXT NOT NULL, name TEXT NOT NULL,
 project TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 description TEXT NOT NULL, created_ms INTEGER NOT NULL, created_by TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(domain, name));
CREATE TABLE aws_datazone_assets(
 id TEXT NOT NULL PRIMARY KEY, domain TEXT NOT NULL,
 project TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 type_name TEXT NOT NULL, latest INTEGER NOT NULL CHECK(latest >= 1), seq INTEGER NOT NULL,
 FOREIGN KEY(domain, type_name) REFERENCES aws_datazone_asset_types(domain, name));
CREATE INDEX aws_datazone_assets_type ON aws_datazone_assets(domain, type_name);
CREATE INDEX aws_datazone_assets_project ON aws_datazone_assets(project);
CREATE TABLE aws_datazone_asset_revisions(
 asset TEXT NOT NULL REFERENCES aws_datazone_assets(id) ON DELETE CASCADE, revision INTEGER NOT NULL,
 name TEXT NOT NULL, description TEXT NOT NULL, created_ms INTEGER NOT NULL, created_by TEXT NOT NULL,
 PRIMARY KEY(asset, revision));
CREATE TABLE aws_datazone_listings(
 id TEXT NOT NULL PRIMARY KEY, asset TEXT NOT NULL UNIQUE REFERENCES aws_datazone_assets(id) ON DELETE CASCADE,
 domain TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('ACTIVE','INACTIVE')), revision INTEGER NOT NULL,
 updated_ms INTEGER NOT NULL, updated_by TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE INDEX aws_datazone_listings_domain ON aws_datazone_listings(domain, seq);
CREATE TABLE aws_datazone_listing_revisions(
 listing TEXT NOT NULL REFERENCES aws_datazone_listings(id) ON DELETE CASCADE, revision INTEGER NOT NULL,
 asset_revision INTEGER NOT NULL, created_ms INTEGER NOT NULL, created_by TEXT NOT NULL,
 PRIMARY KEY(listing, revision));
CREATE TABLE aws_datazone_requests(
 id TEXT NOT NULL PRIMARY KEY, domain TEXT NOT NULL,
 listing TEXT NOT NULL, listing_revision INTEGER NOT NULL,
 owner TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 subscriber TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 reason TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('PENDING','ACCEPTED','REJECTED')),
 comment TEXT NOT NULL, reviewer TEXT NOT NULL,
 created_ms INTEGER NOT NULL, created_by TEXT NOT NULL, updated_ms INTEGER NOT NULL, updated_by TEXT NOT NULL, seq INTEGER NOT NULL,
 FOREIGN KEY(listing, listing_revision) REFERENCES aws_datazone_listing_revisions(listing, revision) ON DELETE CASCADE);
CREATE UNIQUE INDEX aws_datazone_requests_pending ON aws_datazone_requests(listing, subscriber) WHERE status='PENDING';
CREATE INDEX aws_datazone_requests_domain ON aws_datazone_requests(domain, seq);
CREATE INDEX aws_datazone_requests_owner ON aws_datazone_requests(owner);
CREATE INDEX aws_datazone_requests_subscriber ON aws_datazone_requests(subscriber);
CREATE TABLE aws_datazone_subscriptions(
 id TEXT NOT NULL PRIMARY KEY, domain TEXT NOT NULL,
 request TEXT NOT NULL UNIQUE REFERENCES aws_datazone_requests(id) ON DELETE CASCADE,
 listing TEXT NOT NULL, subscriber TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('APPROVED','REVOKED')),
 created_ms INTEGER NOT NULL, created_by TEXT NOT NULL, updated_ms INTEGER NOT NULL, updated_by TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE UNIQUE INDEX aws_datazone_subscriptions_approved ON aws_datazone_subscriptions(listing, subscriber) WHERE status='APPROVED';
CREATE INDEX aws_datazone_subscriptions_domain ON aws_datazone_subscriptions(domain, seq);
CREATE TABLE aws_datazone_tokens(
 domain TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 operation TEXT NOT NULL, principal TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, result TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(domain, operation, principal, token));
CREATE TABLE aws_emr_clusters(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, release TEXT NOT NULL,
 created_ms INTEGER NOT NULL, keep_alive INTEGER NOT NULL CHECK(keep_alive IN (0,1)),
 service_role TEXT NOT NULL, service_role_id TEXT NOT NULL,
 profile TEXT NOT NULL, profile_id TEXT NOT NULL, role TEXT NOT NULL, role_id TEXT NOT NULL,
 group_name TEXT NOT NULL, tags TEXT NOT NULL, principal TEXT NOT NULL,
 terminate_ms INTEGER, terminate_reason TEXT CHECK(terminate_reason IN ('USER_REQUEST','ALL_STEPS_COMPLETED')),
 UNIQUE(region,id));
CREATE TABLE aws_emr_steps(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, cluster_id TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 src_bucket TEXT NOT NULL, src_prefix TEXT NOT NULL, dst_bucket TEXT NOT NULL, dst_prefix TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('PENDING','COMPLETED','FAILED')),
 cancel_ms INTEGER, started_ms INTEGER, ended_ms INTEGER, reason TEXT, detail TEXT,
 files INTEGER, bytes INTEGER,
 UNIQUE(region,id), FOREIGN KEY(region,cluster_id) REFERENCES aws_emr_clusters(region,id) ON DELETE CASCADE);
CREATE INDEX aws_emr_steps_cluster ON aws_emr_steps(region,cluster_id,seq);
CREATE TABLE aws_qs_data_sources(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 bucket TEXT NOT NULL, key TEXT NOT NULL, gen INTEGER NOT NULL DEFAULT 1,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE, UNIQUE(region,id));
CREATE TABLE aws_qs_data_sets(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 source_arn TEXT NOT NULL, physical TEXT NOT NULL, columns TEXT NOT NULL, gen INTEGER NOT NULL DEFAULT 1,
 total_rows INTEGER NOT NULL DEFAULT 0, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 seq INTEGER NOT NULL UNIQUE, UNIQUE(region,id));
CREATE TABLE aws_qs_ingestions(
 data_set TEXT NOT NULL REFERENCES aws_qs_data_sets(arn) ON DELETE CASCADE, id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('COMPLETED','FAILED')), error_type TEXT, error_message TEXT,
 rows_ingested INTEGER, rows_dropped INTEGER, total_rows INTEGER, size_bytes INTEGER,
 request_type TEXT NOT NULL, created_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE, PRIMARY KEY(data_set,id));
CREATE TABLE aws_qs_refreshes(
 data_set TEXT NOT NULL REFERENCES aws_qs_data_sets(arn) ON DELETE CASCADE, id TEXT NOT NULL,
 created_ms INTEGER NOT NULL, PRIMARY KEY(data_set,id));
CREATE TABLE aws_qs_groups(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, namespace TEXT NOT NULL, name TEXT NOT NULL, description TEXT,
 created_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE, UNIQUE(region,namespace,name));
CREATE TABLE aws_qs_analyses(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, definition TEXT NOT NULL,
 data_sets TEXT NOT NULL, sheets TEXT NOT NULL, updated INTEGER NOT NULL DEFAULT 0, created_ms INTEGER NOT NULL,
 updated_ms INTEGER NOT NULL, deleted_until_ms INTEGER, seq INTEGER NOT NULL UNIQUE, UNIQUE(region,id));
CREATE TABLE aws_qs_dashboards(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 published INTEGER NOT NULL CHECK(published>=1), next_version INTEGER NOT NULL CHECK(next_version>=2),
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, published_ms INTEGER NOT NULL,
 seq INTEGER NOT NULL UNIQUE, UNIQUE(region,id));
CREATE TABLE aws_qs_dashboard_versions(
 dashboard TEXT NOT NULL REFERENCES aws_qs_dashboards(arn) ON DELETE CASCADE, version INTEGER NOT NULL CHECK(version>=1),
 definition TEXT NOT NULL, data_sets TEXT NOT NULL, sheets TEXT NOT NULL, description TEXT, publish_options TEXT,
 created_ms INTEGER NOT NULL, PRIMARY KEY(dashboard,version));
CREATE TABLE aws_qs_dashboard_grants(
 dashboard TEXT NOT NULL REFERENCES aws_qs_dashboards(arn) ON DELETE CASCADE, principal TEXT NOT NULL,
 actions TEXT NOT NULL, PRIMARY KEY(dashboard,principal));
CREATE TABLE aws_deadline_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL,
 farm_arn TEXT NOT NULL,
 queue_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 job_id TEXT NOT NULL,
 arn TEXT NOT NULL UNIQUE,
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 priority INTEGER NOT NULL CHECK(priority BETWEEN 0 AND 100),
 lifecycle TEXT NOT NULL CHECK(lifecycle IN ('CREATE_COMPLETE','CREATE_FAILED','ARCHIVED')),
 lifecycle_message TEXT NOT NULL DEFAULT '',
 target TEXT NOT NULL DEFAULT '',
 template TEXT NOT NULL,
 template_type TEXT NOT NULL CHECK(template_type IN ('JSON','YAML')),
 parameters TEXT NOT NULL DEFAULT '{}',
 max_failed INTEGER,
 max_retries INTEGER,
 max_workers INTEGER NOT NULL DEFAULT -1,
 storage_profile TEXT NOT NULL DEFAULT '',
 source_job TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL,
 created_by TEXT NOT NULL,
 updated_ms INTEGER,
 updated_by TEXT NOT NULL DEFAULT '',
 client_token TEXT NOT NULL DEFAULT '',
 fingerprint TEXT NOT NULL DEFAULT '',
 UNIQUE(queue_arn, job_id));
CREATE UNIQUE INDEX aws_deadline_jobs_token ON aws_deadline_jobs(queue_arn, client_token) WHERE client_token <> '';
CREATE INDEX aws_deadline_jobs_farm ON aws_deadline_jobs(farm_arn);
CREATE TABLE aws_deadline_steps(
 job_arn TEXT NOT NULL REFERENCES aws_deadline_jobs(arn) ON DELETE CASCADE,
 step_id TEXT NOT NULL,
 position INTEGER NOT NULL,
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 depends TEXT NOT NULL DEFAULT '[]',
 parameter_space TEXT NOT NULL DEFAULT '',
 capabilities TEXT NOT NULL DEFAULT '',
 target TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL,
 updated_ms INTEGER,
 updated_by TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(job_arn, step_id),
 UNIQUE(job_arn, position));
CREATE TABLE aws_deadline_tasks(
 job_arn TEXT NOT NULL,
 step_id TEXT NOT NULL,
 position INTEGER NOT NULL,
 parameters TEXT NOT NULL DEFAULT '{}',
 status TEXT NOT NULL CHECK(status IN ('PENDING','READY','SUSPENDED','CANCELED','FAILED','SUCCEEDED')),
 target TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL,
 updated_ms INTEGER,
 updated_by TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(job_arn, step_id, position),
 FOREIGN KEY(job_arn, step_id) REFERENCES aws_deadline_steps(job_arn, step_id) ON DELETE CASCADE);
CREATE TABLE aws_pcs_jobs(
	seq INTEGER PRIMARY KEY AUTOINCREMENT, cluster TEXT NOT NULL, id INTEGER NOT NULL, region TEXT NOT NULL, queue TEXT NOT NULL,
	state TEXT NOT NULL, need INTEGER NOT NULL, document TEXT NOT NULL, script TEXT NOT NULL, output TEXT, UNIQUE(cluster,id));
CREATE INDEX aws_pcs_jobs_unfinished ON aws_pcs_jobs(seq) WHERE state IN ('PENDING','RUNNING');
CREATE TRIGGER aws_pcs_cluster_removed AFTER DELETE ON aws_catalog_resources WHEN old.service='pcs' AND old.kind='cluster'
BEGIN DELETE FROM aws_pcs_jobs WHERE cluster=old.arn; END;
CREATE TABLE aws_sar_versions(
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	application TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	semver TEXT NOT NULL,
	created TEXT NOT NULL,
	source_code_url TEXT,
	parameters TEXT NOT NULL,
	capabilities TEXT NOT NULL, dependencies TEXT, template TEXT,
	UNIQUE(application, semver));
CREATE TABLE aws_sar_unshared(
	application TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	org TEXT NOT NULL,
	PRIMARY KEY(application, org));
CREATE TABLE aws_mi_jobs(
 region TEXT NOT NULL, datastore TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL, name TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('COMPLETED','FAILED')), role TEXT NOT NULL, input TEXT NOT NULL, output TEXT NOT NULL,
 submitted TEXT NOT NULL, message TEXT, PRIMARY KEY(region, datastore, id));
CREATE TABLE aws_mi_versions(
 arn TEXT NOT NULL, version INTEGER NOT NULL CHECK(version > 0), metadata TEXT NOT NULL,
 workflow TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, forced INTEGER NOT NULL DEFAULT 0, message TEXT,
 PRIMARY KEY(arn, version));
CREATE TABLE aws_healthlake_resources(
 datastore TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 type TEXT NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL CHECK(version > 0), body TEXT,
 PRIMARY KEY(datastore, type, id));
CREATE TABLE aws_omics_reference_content(
 arn TEXT PRIMARY KEY,
 region TEXT NOT NULL,
 source BLOB NOT NULL,
 fai BLOB NOT NULL);
CREATE TABLE aws_omics_read_set_content(
 arn TEXT NOT NULL,
 file TEXT NOT NULL,
 data BLOB NOT NULL,
 PRIMARY KEY(arn, file));
CREATE TABLE aws_catalog_keyspaces_rows(
 id INTEGER PRIMARY KEY, owner INTEGER NOT NULL, pk BLOB NOT NULL, ck BLOB NOT NULL,
 data BLOB NOT NULL, expires INTEGER, size INTEGER NOT NULL, UNIQUE(owner, pk, ck));
CREATE INDEX aws_catalog_keyspaces_rows_size ON aws_catalog_keyspaces_rows(owner, size);
CREATE INDEX aws_catalog_keyspaces_rows_expiry ON aws_catalog_keyspaces_rows(expires) WHERE expires IS NOT NULL;
CREATE TRIGGER aws_catalog_keyspaces_rows_owner AFTER DELETE ON aws_catalog_resources WHEN OLD.service='keyspaces' AND OLD.kind='table'
BEGIN DELETE FROM aws_catalog_keyspaces_rows WHERE owner=OLD.seq; END;
CREATE TABLE aws_grafana_permissions(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	user_type TEXT NOT NULL CHECK(user_type IN ('SSO_USER','SSO_GROUP')),
	user_id TEXT NOT NULL,
	role TEXT NOT NULL CHECK(role IN ('ADMIN','EDITOR','VIEWER')),
	UNIQUE(workspace_arn,user_type,user_id));
CREATE TABLE aws_b2bi_jobs(
		region TEXT NOT NULL, job_id TEXT NOT NULL, transformer_id TEXT NOT NULL,
		status TEXT NOT NULL CHECK(status IN ('running','succeeded','failed')),
		message TEXT NOT NULL, created_ms INTEGER NOT NULL,
		output_bucket TEXT, output_key TEXT,
		PRIMARY KEY(region, job_id));
CREATE TABLE aws_qbusiness_documents(
	index_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	document_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	title TEXT,
	content_type TEXT NOT NULL CHECK(content_type IN ('PLAIN_TEXT','MD','CSV','JSON')),
	body TEXT NOT NULL,
	bytes INTEGER NOT NULL CHECK(bytes >= 0),
	attributes TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('INDEXED','UPDATED')),
	created_ms INTEGER NOT NULL,
	updated_ms INTEGER NOT NULL, source_arn TEXT REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, source_key TEXT,
	PRIMARY KEY(index_arn, document_id),
	UNIQUE(index_arn, seq));
CREATE TABLE aws_qbusiness_syncs(
	source_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	execution_id TEXT NOT NULL,
	started_ms INTEGER NOT NULL,
	ended_ms INTEGER NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('SUCCEEDED','INCOMPLETE','FAILED')),
	message TEXT NOT NULL,
	metrics TEXT NOT NULL,
	PRIMARY KEY(source_arn, seq));
CREATE INDEX aws_qbusiness_documents_source ON aws_qbusiness_documents(source_arn);
CREATE TABLE aws_connect_contacts(
 arn TEXT PRIMARY KEY,
 instance_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL, name TEXT NOT NULL, description TEXT, flow_id TEXT NOT NULL,
 attributes TEXT NOT NULL, queue_id TEXT, enqueued_ms INTEGER,
 initiated_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 disconnected_ms INTEGER, disconnect_reason TEXT,
 client_token TEXT, fingerprint TEXT NOT NULL,
 UNIQUE(instance_arn, id));
CREATE UNIQUE INDEX aws_connect_contacts_token ON aws_connect_contacts(instance_arn, client_token) WHERE client_token IS NOT NULL;
CREATE INDEX aws_connect_contacts_queue ON aws_connect_contacts(instance_arn, queue_id);
CREATE TABLE aws_chime_app_users(seq INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT NOT NULL UNIQUE, app_instance TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, region TEXT NOT NULL, name TEXT NOT NULL, metadata TEXT, token TEXT NOT NULL, fingerprint TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL);
CREATE INDEX aws_chime_app_users_instance ON aws_chime_app_users(app_instance, seq);
CREATE TABLE aws_chime_channels(seq INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT NOT NULL UNIQUE, app_instance TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, region TEXT NOT NULL, name TEXT NOT NULL, mode TEXT NOT NULL CHECK(mode IN ('UNRESTRICTED','RESTRICTED')), privacy TEXT NOT NULL CHECK(privacy IN ('PUBLIC','PRIVATE')), metadata TEXT, created_by TEXT NOT NULL, moderator INTEGER REFERENCES aws_chime_app_users(seq) ON DELETE SET NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL);
CREATE INDEX aws_chime_channels_instance ON aws_chime_channels(app_instance, seq);
CREATE TABLE aws_chime_memberships(seq INTEGER PRIMARY KEY AUTOINCREMENT, channel TEXT NOT NULL REFERENCES aws_chime_channels(arn) ON DELETE CASCADE, member TEXT NOT NULL REFERENCES aws_chime_app_users(arn) ON DELETE CASCADE, type TEXT NOT NULL CHECK(type IN ('DEFAULT','HIDDEN')), invited_by TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, UNIQUE(channel, member));
CREATE TABLE aws_chime_meetings(id TEXT PRIMARY KEY, region TEXT NOT NULL, external_id TEXT NOT NULL, host_id TEXT, media_region TEXT NOT NULL, features TEXT NOT NULL, tenants TEXT NOT NULL, max_attendees INTEGER NOT NULL CHECK(max_attendees BETWEEN 1 AND 250), token TEXT NOT NULL, fingerprint TEXT NOT NULL, created_ms INTEGER NOT NULL);
CREATE INDEX aws_chime_meetings_token ON aws_chime_meetings(region, token);
CREATE TABLE aws_chime_attendees(seq INTEGER PRIMARY KEY AUTOINCREMENT, meeting TEXT NOT NULL REFERENCES aws_chime_meetings(id) ON DELETE CASCADE, id TEXT NOT NULL UNIQUE, external_user_id TEXT NOT NULL, external_key TEXT NOT NULL, join_token TEXT NOT NULL, capabilities TEXT, UNIQUE(meeting, external_key));
CREATE TABLE swf_domains(
	region TEXT NOT NULL, name TEXT NOT NULL, status TEXT NOT NULL, description TEXT NOT NULL,
	retention TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL, deprecated_ms INTEGER,
	PRIMARY KEY(region, name));
CREATE TABLE swf_types(
	region TEXT NOT NULL, domain TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL,
	status TEXT NOT NULL, description TEXT NOT NULL, config TEXT NOT NULL, created_ms INTEGER NOT NULL, deprecated_ms INTEGER,
	PRIMARY KEY(region, domain, kind, name, version),
	FOREIGN KEY(region, domain) REFERENCES swf_domains(region, name) ON DELETE CASCADE);
CREATE TABLE swf_executions(
	region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL, workflow_id TEXT NOT NULL,
	type_name TEXT NOT NULL, type_version TEXT NOT NULL, status TEXT NOT NULL, close_status TEXT NOT NULL,
	start_ms INTEGER NOT NULL, close_ms INTEGER NOT NULL, tags TEXT NOT NULL, config TEXT NOT NULL,
	cancel_requested INTEGER NOT NULL, last_activity_ms INTEGER NOT NULL, context TEXT NOT NULL,
	next_event INTEGER NOT NULL, pending INTEGER NOT NULL, deadline_ms INTEGER NOT NULL,
	PRIMARY KEY(region, domain, run_id),
	FOREIGN KEY(region, domain) REFERENCES swf_domains(region, name) ON DELETE CASCADE);
CREATE UNIQUE INDEX swf_open_workflow ON swf_executions(region, domain, workflow_id) WHERE status='OPEN';
CREATE INDEX swf_due ON swf_executions(region, domain, deadline_ms, run_id) WHERE status='OPEN';
CREATE TABLE swf_events(
	region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL, event_id INTEGER NOT NULL,
	ts_ms INTEGER NOT NULL, type TEXT NOT NULL, attr_key TEXT NOT NULL, attrs TEXT NOT NULL,
	PRIMARY KEY(region, domain, run_id, event_id),
	FOREIGN KEY(region, domain, run_id) REFERENCES swf_executions(region, domain, run_id) ON DELETE CASCADE);
CREATE TABLE swf_tasks(
	token TEXT PRIMARY KEY, region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL, kind TEXT NOT NULL,
	task_list TEXT NOT NULL, priority INTEGER NOT NULL, seq INTEGER NOT NULL, activity_id TEXT NOT NULL,
	activity_name TEXT NOT NULL, activity_version TEXT NOT NULL, input TEXT NOT NULL,
	scheduled_event INTEGER NOT NULL, started_event INTEGER NOT NULL, scheduled_ms INTEGER NOT NULL,
	started_ms INTEGER NOT NULL, heartbeat_ms INTEGER NOT NULL, heartbeat_details TEXT NOT NULL,
	to_start TEXT NOT NULL, to_close TEXT NOT NULL, start_to_close TEXT NOT NULL, heartbeat TEXT NOT NULL,
	FOREIGN KEY(region, domain, run_id) REFERENCES swf_executions(region, domain, run_id) ON DELETE CASCADE);
CREATE INDEX swf_task_queue ON swf_tasks(region, domain, kind, task_list, started_event, priority DESC, seq);
CREATE INDEX swf_task_run ON swf_tasks(region, domain, run_id, seq);
CREATE INDEX swf_task_seq ON swf_tasks(seq);
CREATE TABLE swf_timers(
	region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL, timer_id TEXT NOT NULL,
	started_event INTEGER NOT NULL, fire_ms INTEGER NOT NULL,
	PRIMARY KEY(region, domain, run_id, timer_id),
	FOREIGN KEY(region, domain, run_id) REFERENCES swf_executions(region, domain, run_id) ON DELETE CASCADE);
CREATE TABLE swf_activity_cancels(
	token TEXT PRIMARY KEY REFERENCES swf_tasks(token) ON DELETE CASCADE, requested_event INTEGER NOT NULL);
CREATE TABLE swf_children(
	region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL,
	parent_workflow_id TEXT NOT NULL, parent_run_id TEXT NOT NULL, initiated_event INTEGER NOT NULL, started_event INTEGER NOT NULL,
	PRIMARY KEY(region, domain, run_id),
	FOREIGN KEY(region, domain, run_id) REFERENCES swf_executions(region, domain, run_id) ON DELETE CASCADE);
CREATE INDEX swf_children_of ON swf_children(region, domain, parent_run_id);
CREATE TABLE aws_lightsail_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('Disk','StaticIp','Instance')),
 name TEXT NOT NULL,
 id TEXT NOT NULL UNIQUE,
 document TEXT NOT NULL,
 tags TEXT NOT NULL,
 state TEXT CHECK(state IN ('pending','stopped')),
 host INTEGER REFERENCES aws_lightsail_resources(seq),
 path TEXT,
 UNIQUE(region,name),
 UNIQUE(host,path),
 CHECK((state IS NOT NULL)=(kind='Instance')),
 CHECK(host IS NULL OR kind<>'Instance'),
 CHECK((path IS NOT NULL)=(kind='Disk' AND host IS NOT NULL)));
CREATE UNIQUE INDEX aws_lightsail_static_ip_host ON aws_lightsail_resources(host) WHERE kind='StaticIp';
CREATE TABLE aws_lw_deployments(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL,
	id TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL,
	workload TEXT NOT NULL,
	pattern TEXT NOT NULL,
	specifications TEXT NOT NULL,
	tags TEXT NOT NULL,
	status TEXT NOT NULL,
	created_ms INTEGER NOT NULL);
CREATE INDEX aws_lw_deployments_region ON aws_lw_deployments(region, seq);
CREATE TABLE aws_lw_events(
	deployment INTEGER NOT NULL REFERENCES aws_lw_deployments(seq) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	name TEXT NOT NULL,
	description TEXT NOT NULL,
	status TEXT NOT NULL,
	reason TEXT NOT NULL,
	at_ms INTEGER NOT NULL,
	PRIMARY KEY(deployment, seq));
CREATE TABLE aws_mpc_entities(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id)=18 AND id GLOB 'prod-*'),
 region TEXT NOT NULL,
 type TEXT NOT NULL CHECK(type='SaaSProduct'),
 revision INTEGER NOT NULL CHECK(revision>=1),
 details TEXT NOT NULL,
 created_ms INTEGER NOT NULL, modified_ms INTEGER NOT NULL);
CREATE TABLE aws_mpc_change_sets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id)=25),
 region TEXT NOT NULL,
 name TEXT NOT NULL,
 token TEXT, fingerprint TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('PREPARING','SUCCEEDED','CANCELLED','FAILED')),
 changes TEXT NOT NULL,
 start_ms INTEGER NOT NULL, due_ms INTEGER NOT NULL, end_ms INTEGER,
 CHECK((status='PREPARING')=(end_ms IS NULL)),
 UNIQUE(region, token));
CREATE TABLE aws_mpc_change_entities(
 change_set TEXT NOT NULL REFERENCES aws_mpc_change_sets(id) ON DELETE CASCADE,
 entity TEXT NOT NULL,
 PRIMARY KEY(change_set, entity));
CREATE INDEX aws_mpc_change_entities_entity ON aws_mpc_change_entities(entity);
CREATE TABLE aws_mpc_tags(
 arn TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL,
 PRIMARY KEY(arn, key));
CREATE UNIQUE INDEX aws_mpc_product_code
 ON aws_mpc_entities(region, json_extract(details,'$.Description.ProductCode')) WHERE json_valid(details);
CREATE TABLE aws_mp_trials(
 product TEXT PRIMARY KEY NOT NULL REFERENCES aws_mpc_entities(id),
 code TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL UNIQUE, token TEXT UNIQUE,
 created_ms INTEGER NOT NULL,
 agreement_id TEXT UNIQUE, accepted_ms INTEGER, cancelled_ms INTEGER,
 CHECK((agreement_id IS NULL) = (accepted_ms IS NULL)),
 CHECK(cancelled_ms IS NULL OR accepted_ms IS NOT NULL));
CREATE TABLE aws_evs_environments(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, name TEXT, document TEXT NOT NULL,
 hosts TEXT NOT NULL, vlans TEXT NOT NULL, tags TEXT NOT NULL,
 created_ms INTEGER NOT NULL, modified_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE,
 UNIQUE(region,name));
CREATE TABLE aws_evs_host_names(
 region TEXT NOT NULL, host_name TEXT NOT NULL,
 environment TEXT NOT NULL REFERENCES aws_evs_environments(id) ON DELETE CASCADE,
 PRIMARY KEY(region,host_name));
CREATE INDEX aws_evs_host_names_by_environment ON aws_evs_host_names(environment);
CREATE TABLE aws_devops_agent_versions(
 asset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 version INTEGER NOT NULL, metadata TEXT NOT NULL, created TEXT NOT NULL,
 PRIMARY KEY(asset, version));
CREATE TABLE aws_devops_agent_files(
 id INTEGER PRIMARY KEY,
 asset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 path TEXT NOT NULL, first INTEGER NOT NULL, last INTEGER, text INTEGER NOT NULL,
 size INTEGER NOT NULL, digest TEXT NOT NULL,
 metadata TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE INDEX aws_devops_agent_files_asset ON aws_devops_agent_files(asset, path);
CREATE TABLE aws_devops_agent_bodies(
 asset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 digest TEXT NOT NULL, size INTEGER NOT NULL, body BLOB NOT NULL,
 PRIMARY KEY(asset, digest));
CREATE TABLE aws_devops_investigations(
 task TEXT PRIMARY KEY NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 execution TEXT UNIQUE NOT NULL, source TEXT NOT NULL,
 evidence TEXT NOT NULL, finding TEXT NOT NULL);
CREATE TABLE aws_security_agent_artifacts(
 artifact TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 body BLOB NOT NULL);
CREATE TABLE aws_wsi_instances(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 created_ms INTEGER NOT NULL, deleted_ms INTEGER, tags TEXT NOT NULL,
 PRIMARY KEY(region,id));
CREATE TABLE aws_wsi_volumes(
 region TEXT NOT NULL, id TEXT NOT NULL, zone TEXT NOT NULL, created_ms INTEGER NOT NULL,
 instance TEXT, device TEXT,
 PRIMARY KEY(region,id), UNIQUE(region,instance,device),
 CHECK((instance IS NULL) = (device IS NULL)));
CREATE TABLE aws_wsi_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 digest TEXT NOT NULL, resource TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,operation,token));
CREATE TABLE aws_ads_imports (
 id TEXT PRIMARY KEY, region TEXT NOT NULL, name TEXT NOT NULL, uri TEXT NOT NULL,
 token TEXT, fingerprint TEXT NOT NULL, created TEXT NOT NULL, deleted TEXT,
 servers INTEGER NOT NULL, apps INTEGER NOT NULL, UNIQUE(region,token));
CREATE TABLE aws_ads_configurations (
 id TEXT PRIMARY KEY, region TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('APPLICATION','SERVER')),
 name TEXT NOT NULL, external TEXT, import_id TEXT NOT NULL REFERENCES aws_ads_imports(id) ON DELETE CASCADE,
 UNIQUE(region,kind,name), UNIQUE(region,external));
CREATE TABLE aws_ads_members (
 server TEXT NOT NULL REFERENCES aws_ads_configurations(id) ON DELETE CASCADE,
 app TEXT NOT NULL REFERENCES aws_ads_configurations(id) ON DELETE CASCADE, PRIMARY KEY(server,app));
CREATE TABLE aws_mgh_application_states (
 app TEXT PRIMARY KEY REFERENCES aws_ads_configurations(id) ON DELETE CASCADE, status TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE aws_mgh_associations (
 task TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 server TEXT NOT NULL REFERENCES aws_ads_configurations(id) ON DELETE CASCADE, description TEXT NOT NULL,
 PRIMARY KEY(task,server));
CREATE TABLE aws_mgh_updates (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, task TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 updated TEXT NOT NULL, state TEXT NOT NULL, UNIQUE(task,updated));
CREATE TABLE aws_mgh_cursor_key(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
CREATE TABLE aws_ads_agents (
 id TEXT PRIMARY KEY, region TEXT NOT NULL, host TEXT NOT NULL, ip TEXT NOT NULL, mac TEXT NOT NULL, version TEXT NOT NULL,
 health TEXT NOT NULL CHECK(health IN ('HEALTHY','UNHEALTHY','SHUTDOWN')), registered TEXT NOT NULL, pinged TEXT NOT NULL,
 start_requested INTEGER NOT NULL DEFAULT 0, UNIQUE(region,host));
CREATE TABLE aws_ads_tasks (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('EXPORT','DELETE')), doc TEXT NOT NULL, archive BLOB);
CREATE TABLE aws_ads_collectors (
 service TEXT PRIMARY KEY, id TEXT NOT NULL UNIQUE, registered TEXT NOT NULL, pinged TEXT NOT NULL,
 health TEXT NOT NULL CHECK(health IN ('HEALTHY','UNHEALTHY','SHUTDOWN')),
 start_requested INTEGER NOT NULL DEFAULT 0, collecting INTEGER NOT NULL DEFAULT 0);
CREATE TABLE aws_ads_collected (
 server TEXT PRIMARY KEY REFERENCES aws_ads_configurations(id) ON DELETE CASCADE,
 agent TEXT NOT NULL, interfaces TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE aws_ads_sources (service TEXT PRIMARY KEY);
CREATE TABLE aws_auditmanager_folders(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 assessment TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 control_set TEXT NOT NULL, control TEXT NOT NULL, control_name TEXT NOT NULL,
 day TEXT NOT NULL, created_ms INTEGER NOT NULL, author TEXT NOT NULL,
 UNIQUE(assessment, control_set, control, day));
CREATE TABLE aws_auditmanager_evidence(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 folder TEXT NOT NULL REFERENCES aws_auditmanager_folders(id) ON DELETE CASCADE,
 time_ms INTEGER NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('text','s3')),
 value TEXT NOT NULL, selected INTEGER NOT NULL CHECK(selected IN (0,1)), event TEXT);
CREATE INDEX aws_auditmanager_evidence_folder ON aws_auditmanager_evidence(folder, seq);
CREATE TABLE aws_auditmanager_reports(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 assessment TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 assessment_id TEXT NOT NULL, assessment_name TEXT NOT NULL, name TEXT NOT NULL,
 description TEXT NOT NULL, author TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('COMPLETE','FAILED')), created_ms INTEGER NOT NULL,
 bucket TEXT NOT NULL, object_key TEXT NOT NULL);
CREATE INDEX aws_auditmanager_reports_region ON aws_auditmanager_reports(region, seq);
CREATE TABLE aws_auditmanager_collection(region TEXT PRIMARY KEY, seq INTEGER NOT NULL);
CREATE UNIQUE INDEX aws_auditmanager_evidence_event ON aws_auditmanager_evidence(folder, event);
CREATE TABLE aws_cloudmap_key(singleton INTEGER PRIMARY KEY CHECK(singleton=1),secret BLOB NOT NULL CHECK(length(secret)=32));
CREATE TABLE aws_cloudmap_instances(
 region TEXT NOT NULL, service TEXT NOT NULL, id TEXT NOT NULL, attributes TEXT NOT NULL,
 creator TEXT NOT NULL, health TEXT NOT NULL, pending TEXT NOT NULL, due INTEGER NOT NULL,
 seq INTEGER NOT NULL, PRIMARY KEY(region,service,id));
CREATE TABLE aws_cloudmap_operations(
 region TEXT NOT NULL,id TEXT NOT NULL,ns TEXT NOT NULL, service TEXT NOT NULL, instance TEXT NOT NULL,
 kind TEXT NOT NULL, created INTEGER NOT NULL,PRIMARY KEY(region,id));
CREATE TABLE aws_cloudmap_receipts(
 region TEXT NOT NULL,action TEXT NOT NULL,scope TEXT NOT NULL,token TEXT NOT NULL,
 fingerprint TEXT NOT NULL,result TEXT NOT NULL,created INTEGER NOT NULL,
 PRIMARY KEY(region,action,scope,token));
CREATE TABLE aws_dp_pipelines(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, unique_id TEXT NOT NULL,
	description TEXT, created_ms INTEGER NOT NULL,
	latest TEXT, latest_errored INTEGER NOT NULL DEFAULT 0 CHECK(latest_errored IN (0,1)),
	active TEXT, activated INTEGER NOT NULL DEFAULT 0 CHECK(activated IN (0,1)),
	deactivated INTEGER NOT NULL DEFAULT 0 CHECK(deactivated IN (0,1)),
	UNIQUE(region,id), UNIQUE(region,name,unique_id));
CREATE TABLE aws_dp_runs(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	pipeline INTEGER NOT NULL REFERENCES aws_dp_pipelines(seq) ON DELETE CASCADE,
	no INTEGER NOT NULL, activated_ms INTEGER NOT NULL, due_ms INTEGER NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('SCHEDULED','FINISHED','FAILED','CANCELED')),
	started_ms INTEGER, ended_ms INTEGER, error TEXT,
	definition TEXT NOT NULL, role_id TEXT NOT NULL,
	input_version TEXT, output_version TEXT,
	UNIQUE(pipeline,no));
CREATE TABLE aws_devopsguru_stacks(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL,
	name TEXT NOT NULL CHECK(length(name) BETWEEN 1 AND 128),
	UNIQUE(region, name));
CREATE TABLE aws_devopsguru_tag_key(
	region TEXT PRIMARY KEY,
	tag_key TEXT NOT NULL CHECK(length(tag_key) BETWEEN 1 AND 128));
CREATE TABLE aws_devopsguru_tag_values(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL REFERENCES aws_devopsguru_tag_key(region) ON DELETE CASCADE,
	value TEXT NOT NULL CHECK(length(value) <= 256),
	UNIQUE(region, value));
CREATE TABLE aws_devopsguru_deleted(
	region TEXT NOT NULL,
	insight_id TEXT NOT NULL,
	deleted_ms INTEGER NOT NULL,
	PRIMARY KEY(region, insight_id));
CREATE TABLE aws_devopsguru_feedback(
	region TEXT NOT NULL,
	insight_id TEXT NOT NULL,
	feedback TEXT NOT NULL CHECK(feedback IN ('VALID_COLLECTION','RECOMMENDATION_USEFUL','ALERT_TOO_SENSITIVE','DATA_NOISY_ANOMALY','DATA_INCORRECT')),
	seq INTEGER NOT NULL,
	PRIMARY KEY(region, insight_id));
CREATE TABLE aws_dms_instances(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, ident TEXT NOT NULL, arn TEXT NOT NULL UNIQUE, doc TEXT NOT NULL,
	UNIQUE(region, ident));
CREATE TABLE aws_dms_endpoints(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, ident TEXT NOT NULL, arn TEXT NOT NULL UNIQUE, doc TEXT NOT NULL,
	UNIQUE(region, ident));
CREATE TABLE aws_dms_tasks(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, ident TEXT NOT NULL, arn TEXT NOT NULL UNIQUE,
	instance INTEGER NOT NULL REFERENCES aws_dms_instances(seq),
	source INTEGER NOT NULL REFERENCES aws_dms_endpoints(seq),
	target INTEGER NOT NULL REFERENCES aws_dms_endpoints(seq),
	doc TEXT NOT NULL, tables TEXT NOT NULL DEFAULT '[]',
	UNIQUE(region, ident));
CREATE TABLE aws_dms_configs(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, ident TEXT NOT NULL, arn TEXT NOT NULL UNIQUE,
	source INTEGER NOT NULL REFERENCES aws_dms_endpoints(seq),
	target INTEGER NOT NULL REFERENCES aws_dms_endpoints(seq),
	doc TEXT NOT NULL, replication TEXT NOT NULL, tables TEXT NOT NULL DEFAULT '[]',
	UNIQUE(region, ident));
CREATE TABLE aws_a2i_human_loops(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, name TEXT NOT NULL, arn TEXT NOT NULL UNIQUE,
	flow_arn TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('InProgress','Completed','Stopped')),
	created_ms INTEGER NOT NULL, input TEXT NOT NULL, attributes TEXT NOT NULL DEFAULT '',
	output_uri TEXT NOT NULL DEFAULT '',
	UNIQUE(region, name));
CREATE INDEX aws_a2i_human_loops_flow ON aws_a2i_human_loops(region, flow_arn, created_ms, seq);
CREATE TABLE aws_eks_access_policies(
 entry TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 policy TEXT NOT NULL, scope TEXT NOT NULL,
 associated INTEGER NOT NULL, modified INTEGER NOT NULL,
 PRIMARY KEY(entry, policy));
CREATE TABLE aws_eks_namespaces(
 cluster TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 name TEXT NOT NULL, document TEXT NOT NULL, PRIMARY KEY(cluster, name));
CREATE TABLE aws_eks_pods(
 uid TEXT PRIMARY KEY, seq INTEGER NOT NULL UNIQUE,
 cluster TEXT NOT NULL, namespace TEXT NOT NULL, name TEXT NOT NULL,
 profile TEXT, phase TEXT NOT NULL, document TEXT NOT NULL, log BLOB,
 UNIQUE(cluster, namespace, name),
 FOREIGN KEY(cluster, namespace) REFERENCES aws_eks_namespaces(cluster, name) ON DELETE CASCADE);
CREATE TABLE aws_aurora_sql_tables(
 cluster_seq INTEGER NOT NULL, name TEXT NOT NULL, columns TEXT NOT NULL, next_id INTEGER NOT NULL,
 PRIMARY KEY(cluster_seq, name));
CREATE TABLE aws_aurora_sql_rows(
 cluster_seq INTEGER NOT NULL, name TEXT NOT NULL, id INTEGER NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(cluster_seq, name, id),
 FOREIGN KEY(cluster_seq, name) REFERENCES aws_aurora_sql_tables(cluster_seq, name) ON DELETE CASCADE);
CREATE TABLE aws_rds_events(
		seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, at_ms INTEGER NOT NULL,
		arn TEXT NOT NULL, source_type TEXT NOT NULL, source TEXT NOT NULL,
		category TEXT NOT NULL, message TEXT NOT NULL);
CREATE INDEX aws_rds_events_by_time ON aws_rds_events(region, at_ms);
CREATE TABLE aws_medialive_schedule(
 channel_seq INTEGER NOT NULL, ord INTEGER NOT NULL, name TEXT NOT NULL, document TEXT NOT NULL,
 created_ms INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(channel_seq, name));
CREATE UNIQUE INDEX aws_medialive_schedule_order ON aws_medialive_schedule(channel_seq, ord);
CREATE TABLE aws_medialive_starts(channel_seq INTEGER PRIMARY KEY, attempts INTEGER NOT NULL);
CREATE TABLE aws_medialive_alerts(
 channel_seq INTEGER NOT NULL, number INTEGER NOT NULL, pipeline INTEGER NOT NULL, type TEXT NOT NULL, message TEXT NOT NULL,
 set_ms INTEGER NOT NULL, cleared_ms INTEGER,
 PRIMARY KEY(channel_seq, number));
CREATE TABLE aws_dsql_policies(
 region TEXT NOT NULL, cluster TEXT NOT NULL, policy TEXT NOT NULL,
 version INTEGER NOT NULL CHECK(version>=1), present INTEGER NOT NULL CHECK(present IN (0,1)),
 PRIMARY KEY(region,cluster));
CREATE TABLE aws_dsql_receipts(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(region,operation,token));
CREATE TABLE aws_kinesis_authority(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
CREATE TABLE aws_kinesis_records(
 sequence INTEGER PRIMARY KEY AUTOINCREMENT, stream INTEGER NOT NULL, shard INTEGER NOT NULL,
 partition_key TEXT NOT NULL, data BLOB NOT NULL, arrived INTEGER NOT NULL, expires INTEGER NOT NULL);
CREATE INDEX aws_kinesis_shard ON aws_kinesis_records(stream,shard,sequence);
CREATE INDEX aws_kinesis_expiry ON aws_kinesis_records(expires);
CREATE TRIGGER aws_kinesis_delete_stream AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='kinesis' AND OLD.kind='stream' BEGIN
 DELETE FROM aws_kinesis_records WHERE stream=OLD.seq;
 SELECT RAISE(ABORT,'stream records were not retired') WHERE EXISTS(SELECT 1 FROM aws_kinesis_records WHERE stream=OLD.seq);
END;
CREATE TABLE aws_b2bi_profile_quota_requests(
		seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
		requester TEXT NOT NULL, desired REAL NOT NULL CHECK(desired>0 AND desired<=10000000000),
		status TEXT NOT NULL CHECK(status IN ('PENDING','NOT_APPROVED')), created_ms INTEGER NOT NULL);
CREATE UNIQUE INDEX aws_b2bi_profile_quota_pending
			ON aws_b2bi_profile_quota_requests(region) WHERE status='PENDING';
CREATE TABLE aws_kinesisvideo_fragments (
 number INTEGER PRIMARY KEY AUTOINCREMENT,
 stream_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 owner_seq INTEGER NOT NULL, cursor TEXT NOT NULL UNIQUE,
 producer_ms INTEGER NOT NULL, server_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
 media BLOB NOT NULL, digest BLOB NOT NULL
);
CREATE INDEX aws_kinesisvideo_stream_fragments
 ON aws_kinesisvideo_fragments(stream_arn,owner_seq,number);
CREATE TABLE aws_kinesisvideo_creation_clock (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), last_ms INTEGER NOT NULL
);
CREATE TABLE aws_cognito_user_pools (
		account TEXT NOT NULL, region TEXT NOT NULL, pool_id TEXT NOT NULL,
		name TEXT NOT NULL, created_ms INTEGER NOT NULL,
		PRIMARY KEY (account, region, pool_id));
CREATE TABLE aws_cognito_groups (
	account TEXT NOT NULL, region TEXT NOT NULL, pool_id TEXT NOT NULL, name TEXT NOT NULL,
	description TEXT, precedence INTEGER, created_ms INTEGER NOT NULL, modified_ms INTEGER NOT NULL,
	PRIMARY KEY(account, region, pool_id, name),
	FOREIGN KEY(account, region, pool_id) REFERENCES aws_cognito_user_pools(account, region, pool_id) ON DELETE CASCADE
);
CREATE TABLE aws_cognito_directory_subjects (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,sub TEXT NOT NULL,
	PRIMARY KEY(account,region,pool_id,sub),
	FOREIGN KEY(account,region,pool_id) REFERENCES aws_cognito_user_pools(account,region,pool_id) ON DELETE CASCADE);
CREATE TABLE aws_cognito_native_users (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,username TEXT NOT NULL,sub TEXT NOT NULL,
	created_ms INTEGER NOT NULL,enabled INTEGER NOT NULL,status TEXT NOT NULL,salt BLOB NOT NULL,verifier BLOB NOT NULL, modified_ms INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(account,region,pool_id,sub),UNIQUE(account,region,pool_id,username),
	FOREIGN KEY(account,region,pool_id) REFERENCES aws_cognito_user_pools(account,region,pool_id) ON DELETE CASCADE);
CREATE TABLE aws_cognito_membership_groups (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,name TEXT NOT NULL,generation TEXT NOT NULL,
	PRIMARY KEY(account,region,pool_id,name),UNIQUE(account,region,pool_id,generation),
	FOREIGN KEY(account,region,pool_id,name) REFERENCES aws_cognito_groups(account,region,pool_id,name) ON DELETE CASCADE);
CREATE TABLE aws_cognito_memberships (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,generation TEXT NOT NULL,sub TEXT NOT NULL,
	PRIMARY KEY(account,region,pool_id,generation,sub),
	FOREIGN KEY(account,region,pool_id,generation) REFERENCES aws_cognito_membership_groups(account,region,pool_id,generation) ON DELETE CASCADE,
	FOREIGN KEY(account,region,pool_id,sub) REFERENCES aws_cognito_native_users(account,region,pool_id,sub) ON DELETE CASCADE);
CREATE INDEX aws_cognito_memberships_by_user ON aws_cognito_memberships(account,region,pool_id,sub,generation);
CREATE TABLE aws_cognito_password_clients (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,id TEXT NOT NULL UNIQUE,name TEXT NOT NULL,created_ms INTEGER NOT NULL,prevent INTEGER NOT NULL,
	PRIMARY KEY(account,region,pool_id,id),FOREIGN KEY(account,region,pool_id) REFERENCES aws_cognito_user_pools(account,region,pool_id) ON DELETE CASCADE);
CREATE TABLE aws_cognito_password_keys (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,id_der BLOB NOT NULL,access_der BLOB NOT NULL,
	PRIMARY KEY(account,region,pool_id),FOREIGN KEY(account,region,pool_id) REFERENCES aws_cognito_user_pools(account,region,pool_id) ON DELETE CASCADE);
CREATE TABLE aws_cognito_password_families (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,client_id TEXT NOT NULL,sub TEXT NOT NULL,origin_jti TEXT NOT NULL UNIQUE,
	digest BLOB PRIMARY KEY NOT NULL,issued INTEGER NOT NULL,expires INTEGER NOT NULL,revoked INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY(account,region,pool_id,client_id) REFERENCES aws_cognito_password_clients(account,region,pool_id,id) ON DELETE CASCADE,
	FOREIGN KEY(account,region,pool_id,sub) REFERENCES aws_cognito_native_users(account,region,pool_id,sub) ON DELETE CASCADE);
CREATE INDEX aws_cognito_password_families_client ON aws_cognito_password_families(account,region,pool_id,client_id);
CREATE INDEX aws_cognito_password_families_sub ON aws_cognito_password_families(account,region,pool_id,sub);
CREATE TABLE gcp_batch_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, uid TEXT NOT NULL,
 priority INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('QUEUED','SCHEDULED','RUNNING','SUCCEEDED','FAILED','DELETION_IN_PROGRESS','CANCELLATION_IN_PROGRESS','CANCELLED')),
 spec TEXT NOT NULL, events TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL,
 started TEXT NOT NULL DEFAULT '', ended TEXT NOT NULL DEFAULT '', UNIQUE(project, location, id));
CREATE TABLE gcp_batch_tasks(
 job INTEGER NOT NULL REFERENCES gcp_batch_jobs(seq) ON DELETE CASCADE, task INTEGER NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('PENDING','RUNNING','SUCCEEDED','FAILED','UNEXECUTED')),
 retry INTEGER NOT NULL DEFAULT 0, events TEXT NOT NULL, PRIMARY KEY(job, task));
CREATE TABLE gcp_batch_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 job INTEGER NOT NULL, target TEXT NOT NULL, verb TEXT NOT NULL CHECK(verb IN ('cancel','delete')),
 created TEXT NOT NULL, ended TEXT NOT NULL DEFAULT '');
CREATE TABLE gcp_dataflow_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('QUEUED','RUNNING','DONE','FAILED','CANCELLING','CANCELLED')),
 created TEXT NOT NULL, updated TEXT NOT NULL, started TEXT NOT NULL DEFAULT '', ended TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0,
 spec TEXT NOT NULL, messages TEXT NOT NULL DEFAULT '[]', metrics TEXT NOT NULL DEFAULT '[]', UNIQUE(project, location, id));
CREATE TABLE gcp_datastudio_users(project TEXT PRIMARY KEY, email TEXT NOT NULL);
CREATE TABLE gcp_datastudio_assets(project TEXT NOT NULL REFERENCES gcp_datastudio_users(project), name TEXT NOT NULL, document BLOB, PRIMARY KEY(project,name));
CREATE TABLE gcp_ledger_networks(project TEXT PRIMARY KEY, operator_key BLOB NOT NULL, round INTEGER NOT NULL, accounts INTEGER NOT NULL);
CREATE TABLE gcp_ledger_accounts(project TEXT NOT NULL REFERENCES gcp_ledger_networks(project), id TEXT NOT NULL, round INTEGER NOT NULL, document BLOB NOT NULL, PRIMARY KEY(project,id,round));
CREATE TABLE gcp_ledger_keys(project TEXT NOT NULL REFERENCES gcp_ledger_networks(project), id TEXT NOT NULL, pem BLOB NOT NULL, PRIMARY KEY(project,id));
CREATE TABLE gcp_ledger_transactions(project TEXT NOT NULL REFERENCES gcp_ledger_networks(project), digest TEXT NOT NULL, document BLOB NOT NULL, PRIMARY KEY(project,digest));
CREATE TABLE gcp_workflows_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL);
CREATE TABLE gcp_workflows(
 project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, description TEXT NOT NULL, labels TEXT NOT NULL,
 log_level TEXT NOT NULL, history_level TEXT NOT NULL, revision INTEGER NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL,
 PRIMARY KEY(project, location, id));
CREATE TABLE gcp_workflows_revisions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, workflow TEXT NOT NULL, id TEXT NOT NULL,
 source TEXT NOT NULL, environment TEXT NOT NULL, created TEXT NOT NULL,
 FOREIGN KEY(project, location, workflow) REFERENCES gcp_workflows(project, location, id) ON DELETE CASCADE);
CREATE INDEX gcp_workflows_revisions_of ON gcp_workflows_revisions(project, location, workflow);
CREATE TABLE gcp_workflows_executions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, workflow TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 revision INTEGER NOT NULL, revision_id TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('QUEUED','ACTIVE','SUCCEEDED','FAILED','CANCELLED')),
 argument TEXT NOT NULL, labels TEXT NOT NULL, log_level TEXT NOT NULL, history_level TEXT NOT NULL, unbuffered INTEGER NOT NULL,
 created TEXT NOT NULL, started TEXT NOT NULL DEFAULT '', ended TEXT NOT NULL DEFAULT '',
 result TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '',
 seed BLOB NOT NULL, saved INTEGER NOT NULL DEFAULT 0, attempts INTEGER NOT NULL DEFAULT 0, size INTEGER NOT NULL,
 FOREIGN KEY(project, location, workflow) REFERENCES gcp_workflows(project, location, id) ON DELETE CASCADE);
CREATE INDEX gcp_workflows_executions_of ON gcp_workflows_executions(project, location, workflow);
CREATE INDEX gcp_workflows_executions_left ON gcp_workflows_executions(project, seq) WHERE ended='';
CREATE TABLE gcp_workflows_waits(
 execution INTEGER NOT NULL REFERENCES gcp_workflows_executions(seq) ON DELETE CASCADE, number INTEGER NOT NULL, ended INTEGER NOT NULL,
 PRIMARY KEY(execution, number)) WITHOUT ROWID;
CREATE TABLE gcp_workflows_steps(
 execution INTEGER NOT NULL REFERENCES gcp_workflows_executions(seq) ON DELETE CASCADE, entry INTEGER NOT NULL,
 parent INTEGER NOT NULL, previous INTEGER NOT NULL, routine TEXT NOT NULL, step TEXT NOT NULL, kind TEXT NOT NULL, state TEXT NOT NULL,
 created TEXT NOT NULL, updated TEXT NOT NULL, thread TEXT NOT NULL, progress TEXT NOT NULL, number INTEGER NOT NULL, exception TEXT NOT NULL,
 PRIMARY KEY(execution, entry)) WITHOUT ROWID;
CREATE TABLE gcp_eventarc_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL);
CREATE TABLE gcp_eventarc_triggers(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, uid TEXT NOT NULL,
 type TEXT NOT NULL, bucket TEXT NOT NULL, destination TEXT NOT NULL, once INTEGER NOT NULL, labels TEXT NOT NULL,
 created TEXT NOT NULL, updated TEXT NOT NULL, code TEXT NOT NULL DEFAULT '', problem TEXT NOT NULL DEFAULT '', dropped INTEGER NOT NULL DEFAULT 0,
 UNIQUE(project, location, id));
CREATE INDEX gcp_eventarc_triggers_of ON gcp_eventarc_triggers(bucket, type);
CREATE TABLE gcp_eventarc_deliveries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, source INTEGER NOT NULL REFERENCES gcp_eventarc_triggers(seq) ON DELETE CASCADE,
 type TEXT NOT NULL, destination TEXT NOT NULL, bucket TEXT NOT NULL, object TEXT NOT NULL, at TEXT NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL DEFAULT 0);
CREATE INDEX gcp_eventarc_deliveries_of ON gcp_eventarc_deliveries(source);
CREATE TABLE gcp_cloudfunctions_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL);
CREATE TABLE gcp_cloudfunctions_functions(
 project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, spec TEXT NOT NULL, code BLOB NOT NULL,
 kind TEXT NOT NULL, entry TEXT NOT NULL, revision INTEGER NOT NULL,
 PRIMARY KEY(project, location, id));
CREATE TABLE gcp_storage_projects(environment TEXT NOT NULL,id TEXT NOT NULL,number TEXT NOT NULL,PRIMARY KEY(environment,id),UNIQUE(environment,number));
CREATE TABLE gcp_storage_buckets(environment TEXT NOT NULL,name TEXT NOT NULL,project TEXT NOT NULL,location TEXT NOT NULL,created TEXT NOT NULL,PRIMARY KEY(environment,name),FOREIGN KEY(environment,project) REFERENCES gcp_storage_projects(environment,id) ON DELETE RESTRICT);
CREATE TABLE gcp_storage_objects(environment TEXT NOT NULL,bucket TEXT NOT NULL,name TEXT NOT NULL,data BLOB NOT NULL,content_type TEXT NOT NULL,metadata TEXT NOT NULL,generation INTEGER NOT NULL CHECK(generation>0),crc32c TEXT NOT NULL,md5 TEXT NOT NULL,created TEXT NOT NULL,updated TEXT NOT NULL, metageneration INTEGER NOT NULL DEFAULT 1 CHECK(metageneration>0),PRIMARY KEY(environment,bucket,name),FOREIGN KEY(environment,bucket) REFERENCES gcp_storage_buckets(environment,name) ON DELETE RESTRICT);
CREATE TABLE gcp_storage_sequence(environment TEXT PRIMARY KEY,next_generation INTEGER NOT NULL CHECK(next_generation>=0));
CREATE TABLE gcp_storage_uploads(environment TEXT NOT NULL,id TEXT NOT NULL,bucket TEXT NOT NULL,subject TEXT NOT NULL,request TEXT NOT NULL,data BLOB NOT NULL,result TEXT NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(environment,id),FOREIGN KEY(environment,bucket) REFERENCES gcp_storage_buckets(environment,name) ON DELETE CASCADE);
CREATE TABLE gcp_storage_project_owners(environment TEXT NOT NULL,project TEXT NOT NULL,subject TEXT NOT NULL,PRIMARY KEY(environment,project),FOREIGN KEY(environment,project) REFERENCES gcp_storage_projects(environment,id) ON DELETE RESTRICT);
CREATE TRIGGER gcp_eventarc_written AFTER INSERT ON gcp_storage_objects BEGIN
UPDATE gcp_eventarc_triggers SET dropped=dropped+1 WHERE seq IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.finalized') AND seq NOT IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.finalized' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries)));
INSERT INTO gcp_eventarc_deliveries(source,type,destination,bucket,object,at) SELECT seq,type,destination,bucket,json_object('name',NEW.name,'contentType',NEW.content_type,'metadata',NEW.metadata,
 'generation',NEW.generation,'metageneration',NEW.metageneration,'size',length(NEW.data),'crc32c',NEW.crc32c,'md5',NEW.md5,'created',NEW.created,'updated',NEW.updated),
 strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.finalized' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries));
END;
CREATE TRIGGER gcp_eventarc_replaced AFTER UPDATE ON gcp_storage_objects WHEN NEW.generation<>OLD.generation BEGIN
UPDATE gcp_eventarc_triggers SET dropped=dropped+1 WHERE seq IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=OLD.bucket AND type='google.cloud.storage.object.v1.deleted') AND seq NOT IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=OLD.bucket AND type='google.cloud.storage.object.v1.deleted' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries)));
INSERT INTO gcp_eventarc_deliveries(source,type,destination,bucket,object,at) SELECT seq,type,destination,bucket,json_object('name',OLD.name,'contentType',OLD.content_type,'metadata',OLD.metadata,
 'generation',OLD.generation,'metageneration',OLD.metageneration,'size',length(OLD.data),'crc32c',OLD.crc32c,'md5',OLD.md5,'created',OLD.created,'updated',OLD.updated),
 strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM gcp_eventarc_triggers WHERE bucket=OLD.bucket AND type='google.cloud.storage.object.v1.deleted' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries));
UPDATE gcp_eventarc_triggers SET dropped=dropped+1 WHERE seq IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.finalized') AND seq NOT IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.finalized' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries)));
INSERT INTO gcp_eventarc_deliveries(source,type,destination,bucket,object,at) SELECT seq,type,destination,bucket,json_object('name',NEW.name,'contentType',NEW.content_type,'metadata',NEW.metadata,
 'generation',NEW.generation,'metageneration',NEW.metageneration,'size',length(NEW.data),'crc32c',NEW.crc32c,'md5',NEW.md5,'created',NEW.created,'updated',NEW.updated),
 strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.finalized' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries));
END;
CREATE TRIGGER gcp_eventarc_changed AFTER UPDATE ON gcp_storage_objects WHEN NEW.generation=OLD.generation BEGIN
UPDATE gcp_eventarc_triggers SET dropped=dropped+1 WHERE seq IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.metadataUpdated') AND seq NOT IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.metadataUpdated' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries)));
INSERT INTO gcp_eventarc_deliveries(source,type,destination,bucket,object,at) SELECT seq,type,destination,bucket,json_object('name',NEW.name,'contentType',NEW.content_type,'metadata',NEW.metadata,
 'generation',NEW.generation,'metageneration',NEW.metageneration,'size',length(NEW.data),'crc32c',NEW.crc32c,'md5',NEW.md5,'created',NEW.created,'updated',NEW.updated),
 strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM gcp_eventarc_triggers WHERE bucket=NEW.bucket AND type='google.cloud.storage.object.v1.metadataUpdated' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries));
END;
CREATE TRIGGER gcp_eventarc_deleted AFTER DELETE ON gcp_storage_objects BEGIN
UPDATE gcp_eventarc_triggers SET dropped=dropped+1 WHERE seq IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=OLD.bucket AND type='google.cloud.storage.object.v1.deleted') AND seq NOT IN (SELECT seq FROM gcp_eventarc_triggers WHERE bucket=OLD.bucket AND type='google.cloud.storage.object.v1.deleted' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries)));
INSERT INTO gcp_eventarc_deliveries(source,type,destination,bucket,object,at) SELECT seq,type,destination,bucket,json_object('name',OLD.name,'contentType',OLD.content_type,'metadata',OLD.metadata,
 'generation',OLD.generation,'metageneration',OLD.metageneration,'size',length(OLD.data),'crc32c',OLD.crc32c,'md5',OLD.md5,'created',OLD.created,'updated',OLD.updated),
 strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM gcp_eventarc_triggers WHERE bucket=OLD.bucket AND type='google.cloud.storage.object.v1.deleted' ORDER BY seq LIMIT max(0, 1000-(SELECT COUNT(*) FROM gcp_eventarc_deliveries));
END;
CREATE TABLE gcp_catalog_resources(
 api TEXT NOT NULL, name TEXT NOT NULL, parent TEXT NOT NULL, collection TEXT NOT NULL,
 id TEXT NOT NULL, document TEXT NOT NULL, seq INTEGER NOT NULL, generation INTEGER NOT NULL, PRIMARY KEY(api, name));
CREATE INDEX gcp_catalog_resources_parent ON gcp_catalog_resources(api, parent, collection, seq);
CREATE TABLE gcp_catalog_operations(
 api TEXT NOT NULL, name TEXT NOT NULL PRIMARY KEY, scope TEXT NOT NULL, document TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE TABLE gcp_catalog_waiting(
 operation TEXT NOT NULL PRIMARY KEY, api TEXT NOT NULL, resource TEXT NOT NULL);
CREATE TABLE gcp_catalog_requests(
 api TEXT NOT NULL, request_id TEXT NOT NULL, method TEXT NOT NULL, fingerprint TEXT NOT NULL,
 response TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(api, method, request_id));
CREATE TABLE gcp_catalog_sequence(id INTEGER PRIMARY KEY CHECK(id = 1), next INTEGER NOT NULL);
CREATE TABLE gcp_dns_authority(key BLOB NOT NULL);
CREATE TABLE gcp_dns_projects(project TEXT PRIMARY KEY,owner TEXT NOT NULL);
CREATE TABLE gcp_dns_zones(
 id INTEGER PRIMARY KEY AUTOINCREMENT,project TEXT NOT NULL,name TEXT NOT NULL,dns_name TEXT NOT NULL,
 description TEXT NOT NULL,created TEXT NOT NULL,UNIQUE(project,name),
 FOREIGN KEY(project) REFERENCES gcp_dns_projects(project) ON DELETE RESTRICT);
CREATE TABLE gcp_dns_rrsets(
 zone INTEGER NOT NULL,name TEXT NOT NULL,type TEXT NOT NULL,ttl INTEGER NOT NULL,data TEXT NOT NULL,
 PRIMARY KEY(zone,name,type),FOREIGN KEY(zone) REFERENCES gcp_dns_zones(id) ON DELETE CASCADE);
CREATE TABLE gcp_dns_history(
 zone INTEGER NOT NULL,seq INTEGER NOT NULL,document TEXT NOT NULL,
 PRIMARY KEY(zone,seq),FOREIGN KEY(zone) REFERENCES gcp_dns_zones(id) ON DELETE CASCADE);
CREATE TABLE gcp_bigtable_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL,
 parent INTEGER REFERENCES gcp_bigtable_resources(seq) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('instances','clusters','appProfiles','tables')),
 name TEXT NOT NULL, spec TEXT NOT NULL, bytes INTEGER NOT NULL DEFAULT 0 CHECK(bytes>=0),
 UNIQUE(project, name), CHECK((parent IS NULL)=(kind='instances')));
CREATE INDEX gcp_bigtable_resources_parent ON gcp_bigtable_resources(parent);
CREATE TABLE gcp_bigtable_cells(
 tbl INTEGER NOT NULL REFERENCES gcp_bigtable_resources(seq) ON DELETE CASCADE,
 key BLOB NOT NULL, family TEXT NOT NULL, qualifier BLOB NOT NULL, stamp INTEGER NOT NULL, value BLOB NOT NULL,
 PRIMARY KEY(tbl, key, family, qualifier, stamp DESC)) WITHOUT ROWID;
CREATE TABLE gcp_bigtable_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, name TEXT NOT NULL UNIQUE, body TEXT NOT NULL);
CREATE TABLE gcp_trace_projects(project TEXT PRIMARY KEY, owner TEXT NOT NULL);
CREATE TABLE gcp_trace_spans(
		sequence INTEGER PRIMARY KEY AUTOINCREMENT,
		project TEXT NOT NULL REFERENCES gcp_trace_projects(project),
		trace_id TEXT NOT NULL, observed INTEGER NOT NULL, start_time TEXT NOT NULL, end_time TEXT NOT NULL, document TEXT NOT NULL);
CREATE INDEX gcp_trace_by_id ON gcp_trace_spans(project,trace_id,sequence);
CREATE INDEX gcp_trace_by_window ON gcp_trace_spans(project,start_time,end_time);
CREATE INDEX gcp_trace_by_age ON gcp_trace_spans(project,observed);
CREATE TABLE gcp_profiler_projects(project TEXT PRIMARY KEY, owner TEXT NOT NULL);
CREATE TABLE gcp_profiler_profiles(
		sequence INTEGER PRIMARY KEY AUTOINCREMENT,
		project TEXT NOT NULL REFERENCES gcp_profiler_projects(project),
		id TEXT NOT NULL UNIQUE, created INTEGER NOT NULL,
		online INTEGER NOT NULL CHECK(online IN (0,1)),
		type TEXT NOT NULL, deployment TEXT NOT NULL, duration TEXT NOT NULL, labels TEXT NOT NULL,
		start_time TEXT, content BLOB,
		CHECK((content IS NULL)=(start_time IS NULL)), CHECK(online=1 OR content IS NOT NULL));
CREATE INDEX gcp_profiler_by_start ON gcp_profiler_profiles(project,start_time,sequence);
CREATE INDEX gcp_profiler_by_deployment ON gcp_profiler_profiles(project,deployment,type,created);
CREATE TABLE gcp_sql_instances(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, name TEXT NOT NULL,
 spec TEXT NOT NULL, created TEXT NOT NULL, UNIQUE(project, name));
CREATE TABLE gcp_sql_children(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, instance INTEGER NOT NULL REFERENCES gcp_sql_instances(seq) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('databases','users','backupRuns')), key TEXT NOT NULL, spec TEXT NOT NULL, UNIQUE(instance, kind, key));
CREATE TABLE gcp_sql_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL UNIQUE, type TEXT NOT NULL,
 target TEXT NOT NULL, instance INTEGER NOT NULL, child INTEGER NOT NULL DEFAULT 0,
 created TEXT NOT NULL, ended TEXT NOT NULL DEFAULT '', failure TEXT NOT NULL DEFAULT '');
CREATE TABLE gcp_bigquery_datasets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, location TEXT NOT NULL, body TEXT NOT NULL,
 revision INTEGER NOT NULL DEFAULT 1, created INTEGER NOT NULL, modified INTEGER NOT NULL, UNIQUE(project, id));
CREATE TABLE gcp_bigquery_tables(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, dataset INTEGER NOT NULL REFERENCES gcp_bigquery_datasets(seq) ON DELETE CASCADE, id TEXT NOT NULL,
 body TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 1, created INTEGER NOT NULL, modified INTEGER NOT NULL,
 row_count INTEGER NOT NULL DEFAULT 0, stored_bytes INTEGER NOT NULL DEFAULT 0, logical_bytes INTEGER NOT NULL DEFAULT 0, UNIQUE(dataset, id));
CREATE TABLE gcp_bigquery_rows(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, table_seq INTEGER NOT NULL REFERENCES gcp_bigquery_tables(seq) ON DELETE CASCADE,
 insert_id TEXT NOT NULL, added INTEGER NOT NULL, cells TEXT NOT NULL);
CREATE INDEX gcp_bigquery_rows_table ON gcp_bigquery_rows(table_seq, seq);
CREATE TABLE gcp_bigquery_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL,
 body TEXT NOT NULL, rows TEXT NOT NULL, UNIQUE(project, location, id));
CREATE TABLE gcp_earthengine_assets(
 project TEXT NOT NULL, path TEXT NOT NULL, parent TEXT NOT NULL, type TEXT NOT NULL CHECK(type IN ('FOLDER','IMAGE')), updated TEXT NOT NULL,
 size INTEGER NOT NULL, document TEXT NOT NULL, pixels BLOB NOT NULL, PRIMARY KEY(project, path));
CREATE INDEX gcp_earthengine_children ON gcp_earthengine_assets(project, parent, path);
CREATE TABLE gcp_earthengine_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, request TEXT NOT NULL, document TEXT NOT NULL, UNIQUE(project, id));
CREATE TABLE gcp_edge_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('edgeCacheServices','edgeCacheOrigins','edgeCacheKeysets')), id TEXT NOT NULL,
 spec TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, UNIQUE(project, kind, id));
CREATE TABLE gcp_edge_references(
 holder INTEGER NOT NULL REFERENCES gcp_edge_resources(seq) ON DELETE CASCADE,
 target INTEGER NOT NULL REFERENCES gcp_edge_resources(seq), PRIMARY KEY(holder, target));
CREATE INDEX gcp_edge_references_target ON gcp_edge_references(target);
CREATE TABLE gcp_kms_rings(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL,
 created INTEGER NOT NULL, UNIQUE(project, location, id));
CREATE TABLE gcp_kms_keys(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, ring INTEGER NOT NULL REFERENCES gcp_kms_rings(seq) ON DELETE CASCADE,
 id TEXT NOT NULL, spec TEXT NOT NULL, created INTEGER NOT NULL, next_rotation INTEGER,
 primary_number INTEGER NOT NULL DEFAULT 0, last_number INTEGER NOT NULL DEFAULT 0, UNIQUE(ring, id));
CREATE INDEX gcp_kms_keys_rotation ON gcp_kms_keys(next_rotation) WHERE next_rotation IS NOT NULL;
CREATE TABLE gcp_kms_versions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, key INTEGER NOT NULL REFERENCES gcp_kms_keys(seq) ON DELETE CASCADE,
 number INTEGER NOT NULL, algorithm TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('ENABLED','DISABLED','DESTROY_SCHEDULED','DESTROYED')),
 created INTEGER NOT NULL, destroy_at INTEGER, destroyed INTEGER, UNIQUE(key, number));
CREATE INDEX gcp_kms_versions_due ON gcp_kms_versions(destroy_at) WHERE state='DESTROY_SCHEDULED';
CREATE TABLE gcp_kms_material(version INTEGER PRIMARY KEY REFERENCES gcp_kms_versions(seq) ON DELETE CASCADE, data BLOB NOT NULL);
CREATE TABLE gcp_secrets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, name TEXT NOT NULL, spec TEXT NOT NULL,
 created INTEGER NOT NULL, expires INTEGER, etag TEXT NOT NULL, last_number INTEGER NOT NULL DEFAULT 0, UNIQUE(project, name));
CREATE INDEX gcp_secrets_expiry ON gcp_secrets(expires) WHERE expires IS NOT NULL;
CREATE TABLE gcp_secret_versions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, secret INTEGER NOT NULL REFERENCES gcp_secrets(seq) ON DELETE CASCADE,
 number INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('ENABLED','DISABLED','DESTROYED')), created INTEGER NOT NULL,
 destroy_at INTEGER, destroyed INTEGER, checked INTEGER NOT NULL, etag TEXT NOT NULL, UNIQUE(secret, number));
CREATE INDEX gcp_secret_versions_due ON gcp_secret_versions(destroy_at) WHERE destroy_at IS NOT NULL;
CREATE TABLE gcp_parameters(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, name TEXT NOT NULL, spec TEXT NOT NULL,
 created INTEGER NOT NULL, updated INTEGER NOT NULL, UNIQUE(project, name));
CREATE TABLE gcp_parameter_versions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, parameter INTEGER NOT NULL REFERENCES gcp_parameters(seq) ON DELETE CASCADE,
 id TEXT NOT NULL, disabled INTEGER NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL, UNIQUE(parameter, id));
CREATE TABLE gcp_secret_values(version INTEGER PRIMARY KEY REFERENCES gcp_secret_versions(seq) ON DELETE CASCADE, data BLOB NOT NULL);
CREATE TABLE gcp_parameter_values(version INTEGER PRIMARY KEY REFERENCES gcp_parameter_versions(seq) ON DELETE CASCADE, data BLOB NOT NULL);
CREATE TABLE gcp_ca_documents(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, kind TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL,
 spec TEXT NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL, UNIQUE(project, kind, location, id));
CREATE TABLE gcp_ca_authorities(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, pool INTEGER NOT NULL REFERENCES gcp_ca_documents(seq), id TEXT NOT NULL, spec TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('ENABLED','DISABLED','STAGED','AWAITING_USER_ACTIVATION','DELETED')),
 created INTEGER NOT NULL, updated INTEGER NOT NULL, deleted INTEGER, purge_at INTEGER, request BLOB, chain BLOB,
 issued INTEGER NOT NULL DEFAULT 0, last_crl INTEGER NOT NULL DEFAULT 0, UNIQUE(pool, id));
CREATE TABLE gcp_ca_certificates(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, authority INTEGER NOT NULL REFERENCES gcp_ca_authorities(seq) ON DELETE CASCADE,
 pool INTEGER NOT NULL, id TEXT NOT NULL, serial TEXT NOT NULL, spec TEXT NOT NULL, certificate BLOB NOT NULL,
 created INTEGER NOT NULL, updated INTEGER NOT NULL, expires INTEGER NOT NULL, revoked INTEGER, reason TEXT, UNIQUE(pool, id));
CREATE INDEX gcp_ca_certificates_authority ON gcp_ca_certificates(authority);
CREATE TABLE gcp_ca_crls(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, authority INTEGER NOT NULL REFERENCES gcp_ca_authorities(seq) ON DELETE CASCADE,
 number INTEGER NOT NULL, list BLOB NOT NULL, created INTEGER NOT NULL, UNIQUE(authority, number));
CREATE TABLE gcp_ca_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, document TEXT NOT NULL,
 UNIQUE(project, location, id));
CREATE TABLE gcp_ca_keys(version INTEGER PRIMARY KEY REFERENCES gcp_ca_authorities(seq) ON DELETE CASCADE, data BLOB NOT NULL);
CREATE TABLE gcp_error_projects(
		project TEXT PRIMARY KEY, owner TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 0);
CREATE TABLE gcp_error_groups(
		project TEXT NOT NULL REFERENCES gcp_error_projects(project), id TEXT NOT NULL,
		status TEXT NOT NULL, tracking TEXT NOT NULL, PRIMARY KEY(project,id));
CREATE TABLE gcp_error_source_logs(
		project TEXT NOT NULL REFERENCES gcp_error_projects(project), insert_id TEXT NOT NULL,
		stamp TEXT NOT NULL, document TEXT NOT NULL, PRIMARY KEY(project,insert_id));
CREATE INDEX gcp_error_log_time ON gcp_error_source_logs(project,stamp,insert_id);
CREATE TABLE gcp_error_occurrences(
		project TEXT NOT NULL, log_id TEXT NOT NULL, group_id TEXT NOT NULL,
		PRIMARY KEY(project,log_id),
		FOREIGN KEY(project,log_id) REFERENCES gcp_error_source_logs(project,insert_id),
		FOREIGN KEY(project,group_id) REFERENCES gcp_error_groups(project,id));
CREATE TABLE gcp_appengine_applications(
 project TEXT PRIMARY KEY, location TEXT NOT NULL, serving_status TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE gcp_appengine_services(
 project TEXT NOT NULL, id TEXT NOT NULL, shard_by TEXT NOT NULL, created TEXT NOT NULL,
 PRIMARY KEY(project, id), FOREIGN KEY(project) REFERENCES gcp_appengine_applications(project) ON DELETE RESTRICT);
CREATE TABLE gcp_appengine_versions(
 project TEXT NOT NULL, service TEXT NOT NULL, id TEXT NOT NULL, runtime TEXT NOT NULL, serving_status TEXT NOT NULL,
 env_variables TEXT NOT NULL, deployment TEXT NOT NULL, code BLOB NOT NULL, code_sha256 TEXT NOT NULL, files INTEGER NOT NULL,
 created TEXT NOT NULL, created_by TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(project, service, id), FOREIGN KEY(project, service) REFERENCES gcp_appengine_services(project, id) ON DELETE RESTRICT);
CREATE TABLE gcp_appengine_allocations(
 project TEXT NOT NULL, service TEXT NOT NULL, version TEXT NOT NULL, share INTEGER NOT NULL CHECK(share > 0 AND share <= 1000),
 PRIMARY KEY(project, service, version), FOREIGN KEY(project, service, version) REFERENCES gcp_appengine_versions(project, service, id) ON DELETE RESTRICT);
CREATE TABLE gcp_appengine_firewall(
 project TEXT NOT NULL, priority INTEGER NOT NULL CHECK(priority >= 1 AND priority <= 2147483647), action TEXT NOT NULL,
 source_range TEXT NOT NULL, description TEXT NOT NULL,
 PRIMARY KEY(project, priority), FOREIGN KEY(project) REFERENCES gcp_appengine_applications(project) ON DELETE RESTRICT);
CREATE TABLE gcp_appengine_operations(
 project TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL, document TEXT NOT NULL, PRIMARY KEY(project, id));
CREATE TABLE gcp_appengine_sequence(id INTEGER PRIMARY KEY CHECK(id = 1), next INTEGER NOT NULL);
CREATE TABLE gcp_firebase_projects(environment TEXT NOT NULL,project TEXT NOT NULL,PRIMARY KEY(environment,project),FOREIGN KEY(environment,project) REFERENCES gcp_storage_projects(environment,id) ON DELETE RESTRICT);
CREATE TABLE gcp_firebase_storage_links(environment TEXT NOT NULL,bucket TEXT NOT NULL,PRIMARY KEY(environment,bucket),FOREIGN KEY(environment,bucket) REFERENCES gcp_storage_buckets(environment,name) ON DELETE CASCADE);
CREATE TABLE gcp_pubsub_issued(id INTEGER PRIMARY KEY CHECK(id=1), message INTEGER NOT NULL);
CREATE TABLE gcp_pubsub_topics(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, spec TEXT NOT NULL, UNIQUE(project, id));
CREATE TABLE gcp_pubsub_subscriptions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, topic INTEGER NOT NULL, detached INTEGER NOT NULL DEFAULT 0,
 expires INTEGER NOT NULL, spec TEXT NOT NULL, UNIQUE(project, id));
CREATE INDEX gcp_pubsub_subscriptions_topic ON gcp_pubsub_subscriptions(topic);
CREATE TABLE gcp_pubsub_snapshots(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, topic INTEGER NOT NULL, after INTEGER NOT NULL,
 expires INTEGER NOT NULL, labels TEXT NOT NULL, UNIQUE(project, id));
CREATE TABLE gcp_pubsub_messages(
 seq INTEGER PRIMARY KEY, project TEXT NOT NULL, topic INTEGER NOT NULL, published INTEGER NOT NULL, bytes INTEGER NOT NULL,
 ordering TEXT NOT NULL, attributes TEXT NOT NULL, data BLOB NOT NULL);
CREATE INDEX gcp_pubsub_messages_topic ON gcp_pubsub_messages(topic, published, bytes);
CREATE INDEX gcp_pubsub_messages_project ON gcp_pubsub_messages(project, topic, bytes);
CREATE INDEX gcp_pubsub_messages_ordering ON gcp_pubsub_messages(topic, ordering);
CREATE TABLE gcp_pubsub_deliveries(
 subscription INTEGER NOT NULL REFERENCES gcp_pubsub_subscriptions(seq) ON DELETE CASCADE,
 message INTEGER NOT NULL REFERENCES gcp_pubsub_messages(seq) ON DELETE CASCADE,
 state TEXT NOT NULL CHECK(state IN ('ready','leased','held','acked')),
 due INTEGER NOT NULL, failures INTEGER NOT NULL DEFAULT 0, lease TEXT NOT NULL DEFAULT '', PRIMARY KEY(subscription, message)) WITHOUT ROWID;
CREATE INDEX gcp_pubsub_deliveries_message ON gcp_pubsub_deliveries(message);
CREATE INDEX gcp_pubsub_deliveries_due ON gcp_pubsub_deliveries(due) WHERE state='leased';
CREATE TABLE gcp_pubsub_snapshot_messages(
 snapshot INTEGER NOT NULL REFERENCES gcp_pubsub_snapshots(seq) ON DELETE CASCADE,
 message INTEGER NOT NULL REFERENCES gcp_pubsub_messages(seq) ON DELETE CASCADE, PRIMARY KEY(snapshot, message)) WITHOUT ROWID;
CREATE INDEX gcp_pubsub_snapshot_messages_message ON gcp_pubsub_snapshot_messages(message);
CREATE TABLE gcp_cloudtasks_queues(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, spec TEXT NOT NULL,
 paused INTEGER NOT NULL DEFAULT 0, purged INTEGER NOT NULL DEFAULT 0, tokens REAL NOT NULL, refilled INTEGER NOT NULL, served INTEGER NOT NULL DEFAULT 0, UNIQUE(project, location, id));
CREATE TABLE gcp_cloudtasks_tasks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, queue INTEGER NOT NULL REFERENCES gcp_cloudtasks_queues(seq) ON DELETE CASCADE, id TEXT NOT NULL, named INTEGER NOT NULL,
 bytes INTEGER NOT NULL, created INTEGER NOT NULL, due INTEGER NOT NULL, forced INTEGER NOT NULL DEFAULT 0,
 dispatches INTEGER NOT NULL DEFAULT 0, responses INTEGER NOT NULL DEFAULT 0, first INTEGER NOT NULL DEFAULT 0, previous INTEGER NOT NULL DEFAULT 0, last TEXT NOT NULL DEFAULT '{}',
 spec TEXT NOT NULL, body BLOB NOT NULL, UNIQUE(queue, id));
CREATE INDEX gcp_cloudtasks_tasks_due ON gcp_cloudtasks_tasks(queue, due);
CREATE INDEX gcp_cloudtasks_tasks_room ON gcp_cloudtasks_tasks(queue, bytes);
CREATE INDEX gcp_cloudtasks_tasks_created ON gcp_cloudtasks_tasks(created);
CREATE INDEX gcp_cloudtasks_tasks_forced ON gcp_cloudtasks_tasks(queue, due) WHERE forced>0;
CREATE TABLE gcp_cloudtasks_names(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, queue INTEGER NOT NULL REFERENCES gcp_cloudtasks_queues(seq) ON DELETE CASCADE, id TEXT NOT NULL, ended INTEGER NOT NULL,
 UNIQUE(queue, id));
CREATE INDEX gcp_cloudtasks_names_order ON gcp_cloudtasks_names(queue, seq);
CREATE TABLE gcp_cloudscheduler_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, kind INTEGER NOT NULL DEFAULT 0, spec TEXT NOT NULL, updated INTEGER NOT NULL,
 paused INTEGER NOT NULL DEFAULT 0, forced INTEGER NOT NULL DEFAULT 0, next INTEGER NOT NULL, due INTEGER NOT NULL, planned INTEGER NOT NULL DEFAULT 0, started INTEGER NOT NULL DEFAULT 0,
 attempt INTEGER NOT NULL DEFAULT 0, tries INTEGER NOT NULL DEFAULT 0, retries INTEGER NOT NULL DEFAULT 0, last INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT '',
 UNIQUE(project, location, id));
CREATE TABLE azure_blob_accounts(environment TEXT NOT NULL,account TEXT NOT NULL,owner TEXT NOT NULL,cursor_key BLOB NOT NULL,PRIMARY KEY(environment,account));
CREATE TABLE azure_blob_containers(environment TEXT NOT NULL,account TEXT NOT NULL,name TEXT NOT NULL,etag TEXT NOT NULL,modified TEXT NOT NULL,metadata TEXT NOT NULL,PRIMARY KEY(environment,account,name),FOREIGN KEY(environment,account) REFERENCES azure_blob_accounts(environment,account) ON DELETE RESTRICT);
CREATE TABLE azure_blob_objects(environment TEXT NOT NULL,account TEXT NOT NULL,container TEXT NOT NULL,name TEXT NOT NULL,body BLOB NOT NULL,etag TEXT NOT NULL,modified TEXT NOT NULL,metadata TEXT NOT NULL,content_type TEXT NOT NULL,md5 TEXT NOT NULL,PRIMARY KEY(environment,account,container,name),FOREIGN KEY(environment,account,container) REFERENCES azure_blob_containers(environment,account,name) ON DELETE CASCADE);
CREATE TABLE azure_queue_scope(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),account TEXT NOT NULL,environment TEXT NOT NULL,owner TEXT NOT NULL);
CREATE TABLE azure_queues(name TEXT PRIMARY KEY);
CREATE TABLE azure_queue_messages(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,queue TEXT NOT NULL REFERENCES azure_queues(name) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE,text TEXT NOT NULL,inserted INTEGER NOT NULL,expires INTEGER NOT NULL,
 visible INTEGER NOT NULL,receipt TEXT NOT NULL,dequeues INTEGER NOT NULL DEFAULT 0);
CREATE INDEX azure_queue_ready ON azure_queue_messages(queue,visible,seq);
CREATE TABLE azure_arm_scopes(
 environment TEXT NOT NULL PRIMARY KEY, subscription TEXT NOT NULL, tenant TEXT NOT NULL, owner TEXT NOT NULL);
CREATE TABLE azure_arm_resources(
 key TEXT NOT NULL PRIMARY KEY, id TEXT NOT NULL, subscription TEXT NOT NULL, parent TEXT NOT NULL, type TEXT NOT NULL,
 document TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, generation INTEGER NOT NULL CHECK(generation > 0));
CREATE INDEX azure_arm_resources_parent ON azure_arm_resources(parent, type, seq);
CREATE INDEX azure_arm_resources_subscription ON azure_arm_resources(subscription, type, seq);
CREATE TABLE azure_arm_references(
 source TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 target TEXT NOT NULL REFERENCES azure_arm_resources(key) DEFERRABLE INITIALLY DEFERRED,
 path TEXT NOT NULL, in_use TEXT NOT NULL, PRIMARY KEY(source, path, target));
CREATE INDEX azure_arm_references_target ON azure_arm_references(target);
CREATE TABLE azure_arm_records(
 kind TEXT NOT NULL, key TEXT NOT NULL, scope TEXT NOT NULL, document TEXT NOT NULL, seq INTEGER NOT NULL,
 history TEXT NOT NULL, PRIMARY KEY(kind, key));
CREATE INDEX azure_arm_records_scope ON azure_arm_records(kind, scope, seq);
CREATE INDEX azure_arm_records_history ON azure_arm_records(history, seq);
CREATE TABLE azure_arm_sequence(id INTEGER PRIMARY KEY CHECK(id = 1), next INTEGER NOT NULL);
CREATE TABLE azure_appconfig_revisions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, store TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 until INTEGER, size INTEGER NOT NULL CHECK(size BETWEEN 1 AND 10240), key TEXT NOT NULL CHECK(key<>''), label TEXT NOT NULL,
 etag TEXT NOT NULL UNIQUE, locked INTEGER NOT NULL CHECK(locked IN (0,1)), modified INTEGER NOT NULL,
 content_type TEXT, value TEXT, tags TEXT NOT NULL CHECK(json_valid(tags)), description TEXT, CHECK(until>=modified));
CREATE UNIQUE INDEX azure_appconfig_current ON azure_appconfig_revisions(store,key,label) WHERE until IS NULL;
CREATE INDEX azure_appconfig_order ON azure_appconfig_revisions(store,key,label);
CREATE INDEX azure_appconfig_history ON azure_appconfig_revisions(store,until);
CREATE INDEX azure_appconfig_oldest ON azure_appconfig_revisions(until,seq,size) WHERE until IS NOT NULL;
CREATE TABLE azure_appconfig_snapshots(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, store TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 name TEXT NOT NULL CHECK(name<>''), etag TEXT NOT NULL, created INTEGER NOT NULL, modified INTEGER NOT NULL, expires INTEGER,
 retention INTEGER NOT NULL CHECK(retention>0), size INTEGER NOT NULL CHECK(size BETWEEN 0 AND 1048576), items INTEGER NOT NULL,
 cost INTEGER NOT NULL CHECK(cost>=size), composition TEXT NOT NULL CHECK(composition IN ('key','key_label')), filters TEXT NOT NULL CHECK(json_valid(filters)),
 tags TEXT NOT NULL CHECK(json_valid(tags)), description TEXT, UNIQUE(store,name));
CREATE TABLE azure_appconfig_snapshot_items(
 snapshot INTEGER NOT NULL REFERENCES azure_appconfig_snapshots(seq) ON DELETE CASCADE,
 size INTEGER NOT NULL, key TEXT NOT NULL, label TEXT NOT NULL, etag TEXT NOT NULL, locked INTEGER NOT NULL, modified INTEGER NOT NULL,
 content_type TEXT, value TEXT, tags TEXT NOT NULL, description TEXT, PRIMARY KEY(snapshot,key,label));
CREATE TABLE azure_table_scope(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), account TEXT NOT NULL, environment TEXT NOT NULL, owner TEXT NOT NULL, tick INTEGER NOT NULL);
CREATE TABLE azure_tables(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL COLLATE NOCASE UNIQUE);
CREATE TABLE azure_table_entities(
 table_id INTEGER NOT NULL REFERENCES azure_tables(id) ON DELETE CASCADE, partition_key TEXT NOT NULL, row_key TEXT NOT NULL,
 tick INTEGER NOT NULL, size INTEGER NOT NULL CHECK(size>0), properties TEXT NOT NULL CHECK(json_valid(properties)),
 PRIMARY KEY(table_id,partition_key,row_key));
CREATE INDEX azure_table_sizes ON azure_table_entities(size);
CREATE TABLE azure_keyvault_objects(
 id INTEGER PRIMARY KEY AUTOINCREMENT, vault TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('secrets','keys')), name TEXT NOT NULL COLLATE NOCASE CHECK(name<>''),
 deleted INTEGER, purge INTEGER, UNIQUE(vault,kind,name), CHECK((deleted IS NULL)=(purge IS NULL)));
CREATE INDEX azure_keyvault_due ON azure_keyvault_objects(purge) WHERE purge IS NOT NULL;
CREATE TABLE azure_keyvault_versions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, object INTEGER NOT NULL REFERENCES azure_keyvault_objects(id) ON DELETE CASCADE,
 size INTEGER NOT NULL CHECK(size>0), version TEXT NOT NULL UNIQUE CHECK(length(version)=32), enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 nbf INTEGER, exp INTEGER, created INTEGER NOT NULL, updated INTEGER NOT NULL, content_type TEXT,
 operations TEXT NOT NULL CHECK(json_valid(operations)), tags TEXT NOT NULL CHECK(json_valid(tags)), public TEXT NOT NULL CHECK(json_valid(public)),
 material BLOB NOT NULL CHECK(typeof(material)='blob'));
CREATE INDEX azure_keyvault_order ON azure_keyvault_versions(object,seq);
CREATE TABLE aws_health_appointment_practice (
 domain TEXT PRIMARY KEY NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 revision TEXT NOT NULL,
 first_slot TEXT NOT NULL CHECK(first_slot IN ('none','09:00','10:00','11:00')),
 second_slot TEXT NOT NULL CHECK(second_slot IN ('none','09:00','10:00','11:00')),
 interactions TEXT NOT NULL CHECK(length(interactions)<=4096),
 CHECK(first_slot='none' OR first_slot<>second_slot)
);
