package catalog

// Services returns every reviewed bounded catalog specification.
func Services() []*Service {
	return []*Service{
		// Developer tools and application services.
		amplify, codeConnections, ecr, stepFunctions,
		// Analytics.
		athena, dataExchange, entityResolution, glue, kinesis, managedFlink, openSearch, openSearchServerless, supplyChain,
		// Application integration and messaging.
		appFabric, eventBridge, eventBridgePipes, eventBridgeScheduler, eventBridgeSchemas, managedBlockchain, mwaa, pinpoint, sesV2, smsVoice, socialMessaging,
		// Compute, containers and developer tools.
		appRunner, applicationScaling, autoScaling, codeArtifact, codeBuild, codeCommit, codeDeploy, codePipeline, ecs, eks, elasticBeanstalk, imageBuilder,
		// Management and governance.
		appConfig, awsConfig, cloudControl, cloudTrail, dataLifecycleManager, managedPrometheus, recycleBin, resourceGroups, serviceCatalog, serviceQuotas,
		// Security, identity and compliance.
		acm, acmPCA, detective, ram, securityHub, shield, signer, verifiedPermissions,
		auditManager, cloudDirectory, firewallManager, guardDuty, identityCenter, inspector, macie, networkSecurityManager, paymentCryptography, paymentCryptographyData,
		cloudHSM, continuum, securityIncidentResponse, securityLake,
		// Networking and content delivery, front-end web and mobile, and location.
		appMesh, appSync, cloudMap, deviceFarm, ec2Networking, globalAccelerator, location, networkManager, recoveryControl, recoveryCluster, zonalShift, rtbFabric, vpcLattice,
		// Databases, storage, backup, archive, streaming and messaging.
		auroraDSQL, awsBackup, dataSync, elasticBlockStore, efs, firehose, fsx, glacier, amazonMQ, elastiCache, memoryDB, msk, neptuneAnalytics, oracleDatabaseAtAWS, rds, rdsData, redshift, redshiftData, redshiftServerless, storageGateway, timestreamWrite, timestreamQuery,
		// Machine learning and AI.
		bedrock, bedrockAgentCore, bedrockAgentCoreData, comprehend, comprehendMedical, kendra, lexModels, lexRuntime, novaAct, polly, rekognition, sageMaker, augmentedAIRuntime, sageMakerRuntime, textract, transcribe, translate,
		// End-user computing, game technology and IoT.
		appStream, gameLift, gameLiftStreams, greengrassV2, iotCore, iotData, iotJobsData, iotFleetWise, iotSiteWise, iotTwinMaker, iotWireless,
		secureBrowser, thinClient, workSpaces,
		// Operations, governance, billing configuration and resilience.
		awsOrganizations, accountManagement, controlTower, controlCatalog, billingConductor, budgets, chatbot, health, cloud9, costUsageReports, faultInjection, incidentManager, incidentContacts, licenseManager,
		proton, resilienceHub, resourceExplorer, savingsPlans, computeOptimizer, telcoNetworkBuilder, trustedAdvisor, userNotifications, wellArchitected, xray,
		// Further services from the per-service backlog.
		directConnect, interconnect, groundStation, kinesisVideo, forecast, forecastQuery, fraudDetector, personalize, personalizeRuntime, codeGuruProfiler, codeGuruReviewer, directoryService, directoryServiceData,
		mainframeModernization, migrationHub, discoveryImport, transferFamily, applicationMigration, elasticDisasterRecovery,
		mediaConvert, mediaPackage, mediaPackageV2, mediaPackageVOD, mediaTailor,
		mediaConnect, mediaLive, elementalInference, ivs, ivsChat, ivsRealtime,
		appFlow, cleanRooms, cleanRoomsML, cloudSearch, dataZone, emr, emrServerless, emrContainers, lakeFormation, quickSight,
		deadlineCloud, databaseMigration, costExplorer, bcmDataExports, braket, artifact, aiopsGroup,
		batch, outposts, pcs, serverlessRepo,
		connectHealth, healthImaging, healthLake, omics, keyspaces, grafana,
		b2bi, qBusiness, connect, chimeVoice, chimeIdentity, chimeMediaPipelines, chimeMeetingsService, chimeMessagingService, workMail, wickr, rePostPrivate, networkFirewall, simpleWorkflow, lightsail, dataPipeline, launchWizard, marketplaceCatalog, marketplaceAgreements, marketplaceEntitlements, elasticVMware, devopsGuru, devopsAgent, securityAgent,
		workspacesInstances,
	}
}
