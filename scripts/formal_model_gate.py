"""Fail-closed finite TLC validation; no implementation/refinement proof."""
import hashlib
import json
import os
import re
import shutil
import stat
import subprocess
import tempfile
import time
from pathlib import Path

BASE_MODELS = {'BedrockRuntimeAdmission', 'ELBTargetLifecycle', 'AppEngineTraffic', 'Route53AtomicBatch', 'S3MultipartState', 'AzureBlobState',
 'CatalogConsoleEpoch',
 'CatalogResourceLifecycle',
 'AzurePropertiesEpoch',
 'AzurePropertiesTarget',
 'BlobRange',
 'BrowserSessions',
 'CFNConditionAdmission',
 'CFNConditionMemoDepth',
 'CFNFinalCleanupACK',
 'CFNPhysicalResourceACK',
 'CloudWatchLogsLifecycle',
 'CloudWatchLogsViewEpoch',
 'DynamoDBAdmission',
 'DynamoDBConsoleEpoch',
 'DynamoDBLifecycle',
 'GCPStorageState',
 'IAMManagedPolicies',
 'KMSAliasCatalog',
 'KMSAliasCrypto',
 'KMSAliasesViewEpoch',
 'KMSBootstrapTransaction',
 'KMSKeyState',
 'KMSProtocolAdmission',
 'NativeIAMOwnership',
 'NativeWireProjection',
 'ObjectStore',
 'ProjectAuthority',
 'ProviderActor',
 'ProviderPath',
 'RESTDeploymentSnapshot',
 'RESTProxyEventBoundary',
 'RESTRouteMatching',
 'S3Versions',
 'SQSConsoleEpoch',
 'SQSLifecycle',
 'SQSStorageBudget',
 'SSMParameterState',
 'SakuraDiskAdmission',
 'SakuraDiskMetadata',
 'SakuraDisksViewEpoch',
 'SakuraStartupAdmission',
 'SecretMetadataViewEpoch',
 'SecretVersionListing',
 'SecretsDisclosureChannels',
 'SecretsMutationRefresh',
 'SecretsRevealEpoch',
 'SecretsVersionLifecycle',
 'StackOwnership',
 'StartupTokenVisibility',
 'LandingTopologyState', 'LandingAccessAdmission', 'LoginInputIntent'}
BASE_INVARIANTS = {'BedrockRuntimeAdmission': {'AuthorizationFirst', 'TypeOK', 'SuccessOnlyFromBackend', 'TruthfulFailure', 'BackendOnlyAfterAdmission', 'NoFallback', 'NoCallAfterClose', 'NoPersistence', 'ConcurrencyBound'}, 'ELBTargetLifecycle': {'TypeOK', 'ListenerReferencesExist', 'TargetNeedsGroup', 'HealthCurrent', 'ReportedHealthInUse', 'OnlyAuthorizedChanges', 'OtherTeamUnchanged'}, 'AppEngineTraffic': {'SplitComplete', 'ApplicationParent', 'TypeOK', 'DefaultFirst', 'ServedThroughRouteAndFirewall', 'DenialAtomic', 'OtherTeamUnchanged', 'ApplicationPermanent', 'AllocationsReferenceVersions'}, 'Route53AtomicBatch': {'PendingInvisible', 'TypeOK', 'PreserveSentinel', 'AtomicPair', 'OnlyAuthorizedValid', 'OtherTeamUnchanged'}, 'S3MultipartState': {'TypeOK', 'Budget', 'NoOrphans', 'Cleanup', 'RefusalAtomic'}, 'CatalogConsoleEpoch': {'TypeOK', 'NoUnmountedAcceptance', 'ReloadOnlyAfterAck', 'OnlyCurrentReplies', 'FailureVisible', 'SingleWriter'},
 'CatalogResourceLifecycle': {'PeerFrame', 'QuotaBound', 'FailureFrame', 'FreshIDs', 'TokenOnce', 'GenerationAdvances', 'ChildGuard', 'StaleWriteRejected', 'AuthorizationFirst', 'TokenBinding', 'UniqueNames', 'TypeOK', 'ReplayNoDuplicate'},
 'AzureBlobState': {'BudgetBounded',
                    'ConditionEnforced',
                    'FailureAtomic',
                    'FreshWriteIdentity',
                    'NoDeniedRead',
                    'NoOrphans',
                    'NoUnauthorizedMutation',
                    'PeerStatePreserved',
                    'ReadExact',
                    'TypeOK'},
 'AzurePropertiesEpoch': {'AcceptedOnlyCurrent',
                          'ClearedWhenClosed',
                          'CurrentProperties',
                          'CurrentRequestLoading',
                          'FailureNoDisclosure',
                          'LoadingClearsPrevious',
                          'LocaleStable',
                          'SuccessfulOnly',
                          'TypeOK'},
 'AzurePropertiesTarget': {'DetailCapturedIdentity',
                           'DistinctTargetCarriers',
                           'FieldShapeExact',
                           'NativeHeadOnly',
                           'RequestIdentityExact',
                           'RouteMatchesTarget',
                           'TypeOK'},
 'BlobRange': {'ChecksumBound',
               'ConditionBeforeRange',
               'DeniedNoDisclosure',
               'ExactNormalRead',
               'ExactSelectedBytes',
               'Frame',
               'InvalidRefused',
               'MissingRangeChecksumRefused',
               'NoFullMD5OnPartial',
               'OutOfBoundsRefused',
               'TypeOK'},
 'BrowserSessions': {'AcceptedOnlyLiveParent',
                     'NoBrowserSDKAuthority',
                     'NoRawSDKCookie',
                     'ParentLifetimeBound',
                     'RevokedCookiesDenied',
                     'SDKAuthorityPreserved',
                     'TypeOK',
                     'UnrelatedSessionsPreserved'},
 'CFNConditionAdmission': {'AllConditionsValidated',
                           'BothBranchesValidated',
                           'ConditionalOutputsAbsent',
                           'DisabledDeclarationsValidated',
                           'DisabledResourcesAbsent',
                           'ListNoValuePruned',
                           'MapNoValuePruned',
                           'NoEarlyPublication',
                           'NoResultOnInvalid',
                           'ParameterAdmission',
                           'PlanExact',
                           'SelectedBranchExact',
                           'SelectedLinkValidated',
                           'TypeOK'},
 'CFNConditionMemoDepth': {'AdmissionExact',
                           'AllDefinitionsValidated',
                           'MemoHeightsExact',
                           'MemoValuesExact',
                           'NoCycleMemoized',
                           'NoInvalidGraphAccepted',
                           'NoMalformedMemoized',
                           'NoOverDepthAccepted',
                           'NoUnknownMemoized',
                           'PublishedValuesExact',
                           'RejectedPublishesNoValues',
                           'TypeOK'},
 'CFNFinalCleanupACK': {'FailureAtomic',
                        'NoFalseFinalRecordACK',
                        'PeerFramePreserved',
                        'PendingFrameUnchanged',
                        'TypeOK'},
 'CFNPhysicalResourceACK': {'FailureAtomic',
                            'PeerFramePreserved',
                            'PendingFrameUnchanged',
                            'SuccessPhysicalAbsent',
                            'TypeOK'},
 'CloudWatchLogsLifecycle': {'TypeOK', 'TokenAuthority', 'NoOrphans', 'OnlyAcceptedWrites'},
 'CloudWatchLogsViewEpoch': {'NoUnmountedResults', 'TypeOK', 'FreshResults'},
 'DynamoDBAdmission': {'AcknowledgedRemoval',
                       'ActiveTableRequired',
                       'AdmissionExact',
                       'CanonicalKeys',
                       'CommittedBytes',
                       'CreateCommitted',
                       'DeniedFrame',
                       'InitializedBeforeMutation',
                       'ItemBudget',
                       'ItemCountBudget',
                       'NoOrphans',
                       'PeerFrame',
                       'RefusalFrame',
                       'RemovalAdmissionExact',
                       'SemanticBytes',
                       'StartupAdmission',
                       'StartupRefusedFrame',
                       'StatisticsExact',
                       'TableAdmissionExact',
                       'TableBudget',
                       'TypeOK',
                       'ValidKeysOnly'},
 'DynamoDBConsoleEpoch': {'AckBelongsToCurrentView',
                          'AckClosesDraft',
                          'CancelNoOrphanLoading',
                          'DisplayedKeyBound',
                          'LocalePreservesDraft',
                          'NoStalePublication',
                          'ReadGenerationVerified',
                          'ReadRetryNeverWrites',
                          'SingleSendBeforeACK',
                          'TypeOK'},
 'DynamoDBLifecycle': {'ConditionalAtomicity',
                       'FailedUnchanged',
                       'GenerationChecked',
                       'NoForeignMutation',
                       'NoOrphans',
                       'NoStaleItems',
                       'NoUnauthorizedMutation',
                       'TypeOK'},
 'GCPStorageState': {'Budget',
                     'DeniedFrame',
                     'GenerationFreshness',
                     'GenerationRefusal',
                     'NoOrphans',
                     'NonemptyDeleteRefused',
                     'OtherEnvironmentUnchanged',
                     'OtherProjectUnchanged',
                     'ReadIsolation',
                     'TypeOK'},
 'IAMManagedPolicies': {'AggregateBudget',
                        'AttachmentAuthority',
                        'DefaultExists',
                        'DeleteDependencies',
                        'ExplicitDenyWins',
                        'FailureFrame',
                        'FreshIncarnations',
                        'ImmutableVersions',
                        'PeerFrame',
                        'RoleViewsExact',
                        'TypeOK',
                        'VersionCap',
                        'VersionIDsMonotonic'},
 'KMSAliasCatalog': {'AcknowledgedSuccess',
                     'AdmissionBudgets',
                     'ConcreteTarget',
                     'ContinuationAfterLast',
                     'CreationIdentity',
                     'CursorBound',
                     'FailureFrame',
                     'ListAuthorized',
                     'ListMoreExact',
                     'ListPageExact',
                     'MutationAuthority',
                     'MutationEffect',
                     'NoPartialRead',
                     'PeerRegionFrame',
                     'ReadFrame',
                     'RevisionFresh',
                     'TypeOK'},
 'KMSAliasCrypto': {'AliasResolutionCurrent',
                    'AuthorizationBeforeMismatch',
                    'AuthorizedCryptoStages',
                    'ConcreteKeyAuthorization',
                    'DecryptCounterFrame',
                    'EncryptCounterExact',
                    'FailureCounterFrame',
                    'FailureNoPublication',
                    'NoPublicationBeforeCommit',
                    'OmittedDecryptUsesBlob',
                    'PublishedKeyBound',
                    'TransactionSnapshotStable',
                    'TypeOK',
                    'WriteFailureRefused'},
 'KMSAliasesViewEpoch': {'AckClearsDraft',
                         'AckClosesForm',
                         'ClosedFormHasNoTarget',
                         'CurrentListOutcome',
                         'CurrentTargetMetadata',
                         'DeleteRequiresExactConfirmation',
                         'LocalePreservesIntent',
                         'NoCachedRowsOnFailure',
                         'OnlyVerifiedTargetSubmitted',
                         'ReadRetryNeverWrites',
                         'TypeOK'},
 'KMSBootstrapTransaction': {'AdmissionRequired',
                             'CommitAuthorized',
                             'OperationAuthorized',
                             'PeerFrame',
                             'PreCommitFrame',
                             'PublishedAfterCommit',
                             'RejectedDurableFrame',
                             'SuccessComplete',
                             'SuccessfulScope',
                             'TypeOK'},
 'KMSKeyState': {'EnabledCrypto', 'TypeOK', 'AuthorizedEvents', 'BoundContextAndKey'},
 'KMSProtocolAdmission': {'InfraNotDeny',
                          'MissingIdentityDenied',
                          'NoAuthorityFromWireMetadata',
                          'NoCrossServiceFallback',
                          'NoSuccessWithoutKMSTarget',
                          'TypeOK'},
 'NativeIAMOwnership': {'TypeOK', 'OwnershipExclusive'},
 'NativeWireProjection': {'BadValueRefused',
                          'CompleteProjection',
                          'FailureNoPartial',
                          'OmissionExact',
                          'OrderExact',
                          'SkippedBadDoesNotFail',
                          'TypeOK',
                          'ValueKindsPreserved'},
 'ObjectStore': {'TypeOK', 'NoUnauthorizedMutation', 'NoOrphans', 'DenyWins'},
 'ProjectAuthority': {'ActorUsesPersistedProject',
                      'ConstructorRefusalFrame',
                      'DeniedFrame',
                      'FinitePermissions',
                      'FixedHostConfiguration',
                      'InitializationBindsConfigured',
                      'NoUnboundAdoption',
                      'OnlyActualOwnerAuthorized',
                      'OwnerBindingFrozen',
                      'TypeOK'},
 'ProviderActor': {'AuthenticatedRequestsAttach',
                   'CredentialIdentityPreserved',
                   'CredentialRoleNotWireRole',
                   'NoActorOnRejected',
                   'OperatorExerciseSelection',
                   'ParticipantBound',
                   'TypeOK'},
 'ProviderPath': {'ActorPreserved',
                  'ContextPreserved',
                  'DistinctCarriersRemainDistinct',
                  'EncodedProviderRejected',
                  'EscapedTailPreserved',
                  'ProviderSelectedCorrectly',
                  'SourcePathImmutable',
                  'TailPreserved',
                  'TypeOK',
                  'UnregisteredRejected'},
 'RESTDeploymentSnapshot': {'SnapshotsFrozen', 'NoStageOrphans', 'TypeOK'},
 'RESTProxyEventBoundary': {'ActualRoute',
                            'Admission',
                            'ApplicationData',
                            'BodyPreserved',
                            'CredentialSealed',
                            'FailureNoEvent',
                            'QueryProjection',
                            'TypeOK'},
 'RESTRouteMatching': {'CaptureFidelity',
                       'InvalidTemplateRejected',
                       'MatchOracle',
                       'RejectedShape',
                       'Specificity',
                       'TypeOK'},
 'S3Versions': {'CurrentMatchesLatest', 'TypeOK', 'NoHistoryOrphans'},
 'SQSConsoleEpoch': {'NoUnmountedAcceptance',
                     'OnlyCurrentReplies',
                     'RawReceiptsPrivate',
                     'ReceiptCustodyBound',
                     'TypeOK'},
 'SQSLifecycle': {'AuthorizedMutations',
                  'ChangeOnlyInflight',
                  'FailedMutationAtomic',
                  'FreshReceipt',
                  'IdempotentCreateUnchanged',
                  'NoOrphans',
                  'ReceiptMutationCurrent',
                  'ReceiveOnlyEligible',
                  'ScopedMutation',
                  'TypeOK'},
 'SQSStorageBudget': {'BudgetAccountsPhysical',
                      'DeleteScopeExact',
                      'FailedSendPreservesRows',
                      'ForeignRowsPreserved',
                      'LiveRowsPreserved',
                      'MaintenanceNotBudgetBlocked',
                      'PayloadByteCap',
                      'PhysicalRowCap',
                      'ReadRemovesOwnExpired',
                      'TypeOK'},
 'SSMParameterState': {'DeleteEffect',
                       'DeniedPreservesState',
                       'OtherKeysUnchanged',
                       'OverwriteRefusal',
                       'PutVersion',
                       'ReadIsolation',
                       'TypeOK'},
 'SakuraDiskAdmission': {'ActorBeforeDispatch',
                         'ActorFailureStatus',
                         'AdmissionBeforeLookup',
                         'ConcreteResult',
                         'DeniedFrame',
                         'FailureNoDisclosure',
                         'MappedRealmUsesCopiedHostConfig',
                         'MappedSubjectUsesExerciseIdentity',
                         'MarkerBeforeDispatch',
                         'MarkerFailureStatus',
                         'NoDefaultActorOnExtractionFailure',
                         'NoUnauthorizedLookup',
                         'TypeOK',
                         'UnsupportedNoMutation',
                         'WireHeadersDoNotMapAuthority'},
 'SakuraDiskMetadata': {'ActiveQuota',
                        'AllocatorOnlyCreate',
                        'BindingFrozen',
                        'CreateExact',
                        'DeleteExact',
                        'FailureFrame',
                        'FreshCommittedID',
                        'PeerFrame',
                        'QuotaRefusal',
                        'ReadSnapshot',
                        'StoredIDsBound',
                        'TypeOK',
                        'UpdateExact'},
 'SakuraDisksViewEpoch': {'AcceptedReadScope',
                          'AckClearsDraft',
                          'AckClosesForm',
                          'CancelDraftClear',
                          'LocaleFrame',
                          'NavigationACKFrame',
                          'ReadRetryOnly',
                          'RenderedResourceBound',
                          'RenderedScopeBound',
                          'SingleWriteSend',
                          'StaleReadFrame',
                          'StaleWriteFrame',
                          'SuccessfulReadOnly',
                          'TypeOK'},
 'SakuraStartupAdmission': {'AcceptedConfigExact',
                            'DisabledNoSakura',
                            'EnabledOnlyAuthenticated',
                            'NoEffectsOnRefusal',
                            'RegistrationRequiresSchema',
                            'SchemaRequiresDatabase',
                            'StartupComplete',
                            'TokenOnlyAuthenticated',
                            'TypeOK',
                            'ValidAdmissionAvailable',
                            'ValidationPrecedesEffects'},
 'SecretMetadataViewEpoch': {'CurrentPageOnly',
                             'CursorRequestBound',
                             'LoadingTracksLatest',
                             'LocalePreservesQuery',
                             'MetadataRequestsOnly',
                             'NoRowsOnError',
                             'NoStaleCallbackAcceptance',
                             'NoStaleRenderedError',
                             'NoStaleRenderedMetadata',
                             'ParentRevealClearedForMetadata',
                             'PendingClearsMetadata',
                             'TypeOK',
                             'ValidatedMetadataOnly'},
 'SecretVersionListing': {'ContinuationPosition',
                          'FilterBeforePageLimit',
                          'NoDeniedEmission',
                          'ReadAfterAuthorization',
                          'ReadFramePreserved',
                          'StrictForwardKeyset',
                          'TerminalConverges',
                          'TokenScopeBound',
                          'TypeOK'},
 'SecretsDisclosureChannels': {'DeniedNoRaw',
                               'MetadataLogErrorRedacted',
                               'RawEmissionRequiresGet',
                               'RawRequiresAuthorizedGet',
                               'TypeOK'},
 'SecretsMutationRefresh': {'AckClearsDraft',
                            'AckClosesForm',
                            'FreshFormHasToken',
                            'NoWriteOnReadRetry',
                            'TypeOK'},
 'SecretsRevealEpoch': {'FreshEmissionHistory',
                        'NoUnmountedDisplay',
                        'ReturnedARNMatches',
                        'TypeOK',
                        'VisibleContextMatches'},
 'SecretsVersionLifecycle': {'ActiveHasCurrent',
                             'AuthorizedDisclosure',
                             'AuthorizedVersions',
                             'ImmutableVersions',
                             'NoOrphans',
                             'SeparateCurrentPrevious',
                             'TypeOK',
                             'UniqueLabels'},
 'StackOwnership': {'TypeOK', 'OwnershipExclusive'},
 'StartupTokenVisibility': {'CreatedFilePrivate',
                            'FileIdentityFrozen',
                            'HistoryVisibility',
                            'InvalidFileNeverEmits',
                            'TypeOK'},
 'LandingAccessAdmission': {'ExternalBoundary',
                            'PublicResponse',
                            'TokenBoundary',
                            'TypeOK',
                            'UnknownNeverStatic'},
 'LandingTopologyState': {'CanonicalHTMLAvailable',
                          'DOMSelectionAgrees',
                          'InitialFragmentSelection',
                          'InvalidInputPreservesSelection',
                          'MountUsesLatestSelection',
                          'NodeClickSelectsExact',
                          'PaintUsesLatestSelection',
                          'ProviderSelectsDefault',
                          'RetiredCallbackNoEffect',
                          'RetiredCanvasHidden',
                          'TypeOK',
                          'UnsupportedCanvasHidden'},
 'LoginInputIntent': {'LocaleIntentFrame', 'NoEmptyPOST', 'IntentInvalidatesAsync', 'TypeOK', 'SubmissionSelectionExact', 'NoPOSTWhileBlocked', 'StaleFileCompletionFrame', 'AdoptedValueExact'}}
# Established controls require an explicit gate-policy change before retirement.
REQUIRED_MUTANTS = {'BedrockRuntimeAdmission': {'FallbackBackend', 'OmitMapping', 'ShutdownClaimsBackendFailure', 'OmitEnablement', 'AdmitAfterClose', 'PersistPrompt', 'MisreportMissingModel', 'OmitAuthorization', 'SyntheticDisabledSuccess', 'OmitValidation', 'CallUnsupportedOperation', 'LeakSlot', 'MapBeforeAuthorization', 'IgnoreConcurrency'}, 'ELBTargetLifecycle': {'OmitInUseGuard', 'OmitListenerCascade', 'OmitTargetCascade', 'OmitEpochGuard', 'OmitUnuseReset', 'CheckUnusedGroup', 'OmitAuthorization', 'ChangeOtherTeam'}, 'AppEngineTraffic': {'PartialSplit', 'DeleteDefaultService', 'DeployWithoutApplication', 'OmitOwnerCheck', 'KeepSplitOfDeletedService', 'DeleteVersionWithTraffic', 'OmitDefaultFirst', 'DeleteApplication', 'SplitNamesMissingVersion', 'ChangeOtherTeam', 'ServeUnroutedVersion', 'ServePastFirewall', 'FirstVersionWithoutTraffic'}, 'Route53AtomicBatch': {'ChangeSentinel', 'ExposePendingState', 'HalfBatch', 'OmitAuthorization', 'ChangeOtherTeam', 'OmitValidation'}, 'S3MultipartState': {'OmitPartBudget', 'OmitUploadParent', 'RetainCompletedParts', 'PartialFailure', 'OmitUploadBinding'}, 'CatalogConsoleEpoch': {'OmitReplyEpochGuard', 'DropFailureError', 'ReloadAfterFailedWrite', 'AcceptAfterUnmount', 'AllowConcurrentWrites'},
 'CatalogResourceLifecycle': {'MissingBeforeDenied', 'AllowDuplicateNames', 'RenameToUsedName', 'ReplayCommits', 'IgnoreGeneration', 'TokenToFutureID', 'UpdateKeepsGeneration', 'ReplayCreatesRow', 'WritePeerScope', 'ReuseDeletedID', 'IgnoreQuota', 'DeleteParentWithChildren', 'FaultCommits', 'DeniedCommits'},
 'AzureBlobState': {'ContainerDeleteErasesPeer',
                    'ContainerDeleteLeavesBlobs',
                    'FailedPutCommits',
                    'IgnoreAccountOwner',
                    'IgnoreCreateOnly',
                    'IgnoreStaleETag',
                    'MissingTrustedActor',
                    'OmitByteBudget',
                    'OmitRowBudget',
                    'ReadNeighbor',
                    'ReuseETag'},
 'AzurePropertiesEpoch': {'AcceptFailedHEAD',
                          'BypassCurrentPublication',
                          'CloseKeepsPrevious',
                          'OpenKeepsPrevious',
                          'StaleFinallyClearsBusy'},
 'AzurePropertiesTarget': {'BlobOmitsFields',
                           'ContainerGetsBlobFields',
                           'DropBlobParent',
                           'RequestGET',
                           'WrongKindRoute',
                           'WrongRenderedName'},
 'BlobRange': {'BypassAuthorization',
               'DiscloseFullMD5OnPartial',
               'IgnoreConditionDecision',
               'IgnoreEndClamp',
               'PermitExcessChecksum',
               'ReadMutatesStoredBody',
               'UncheckedBounds',
               'WrongSliceStart'},
 'BrowserSessions': {'IgnoreParentValidity',
                     'LogoutClearsOthers',
                     'LogoutKeepsSession',
                     'LogoutRevokesSDK',
                     'RawOperatorCookie'},
 'CFNConditionAdmission': {'CycleAccepted',
                           'DefaultOverrideBypass',
                           'DisabledDeclarationBypass',
                           'DisabledOutputIncluded',
                           'DisabledResourceIncluded',
                           'EarlyResultPublished',
                           'FailedResultPublished',
                           'InvalidSuppliedAccepted',
                           'ListNoValueRetained',
                           'MapNoValueRetained',
                           'SelectedLinkBypass',
                           'UnknownParameterAccepted',
                           'UnusedElseSyntaxBypass',
                           'WrongSelectedArm'},
 'CFNConditionMemoDepth': {'CacheAliasHeightAsLeaf',
                           'CachedDepthOffByOne',
                           'CachedReturnIgnoresStructuralHeight',
                           'InvertMemoizedValue',
                           'PublishPartialValuesOnFailure',
                           'SkipUnusedDefinitions',
                           'TreatMalformedAsFalse',
                           'TreatUnknownAsFalse',
                           'TreatVisitingAsCompleted'},
 'CFNFinalCleanupACK': {'CommitPartialAfterRefusal',
                        'DeletePeerResource',
                        'IgnoreFinalCleanupACK',
                        'PublishBeforeCleanup'},
 'CFNPhysicalResourceACK': {'CommitFailedPostcondition',
                            'CommitSQLExecFailure',
                            'DeletePeerPhysicalResource',
                            'OmitFinalPhysicalCheck',
                            'PublishBeforeFinalRead',
                            'ReadBeforeLateCleanup',
                            'SkipSecondResource'},
 'CloudWatchLogsLifecycle': {'AcceptInvalidBatch',
                             'OmitDeleteStreamEventCascade',
                             'OmitDeleteEventCascade',
                             'OmitPutAuthority',
                             'OmitTokenGeneration',
                             'OmitTokenTeam'},
 'CloudWatchLogsViewEpoch': {'OmitResponseEpoch', 'AcceptUnmountedReply'},
 'DynamoDBAdmission': {'AcknowledgeIgnoredChildDelete',
                       'AcknowledgeIgnoredCreate',
                       'AcknowledgeIgnoredItemDelete',
                       'AcknowledgeIgnoredTableDelete',
                       'AcknowledgeIgnoredWrite',
                       'AdmitInvalidKey',
                       'BypassStartupValidation',
                       'ChargeWireEncoding',
                       'DirtyOversizeRefusal',
                       'EraseKeyType',
                       'IgnoreAllow',
                       'IgnoreDeny',
                       'IgnoreItemByteCap',
                       'IgnoreItemCountCap',
                       'IgnoreTableCountCap',
                       'OmitNestedOverhead',
                       'RestartLosesStatistics',
                       'SplitNumericAlias',
                       'WriteBeforeInitialization',
                       'WritePeerScope',
                       'WriteWithoutTable',
                       'WrongTableStatistics'},
 'DynamoDBConsoleEpoch': {'ACKKeepsDraft',
                          'ACKKeepsForm',
                          'CancelKeepsLoading',
                          'IgnorePostReadGeneration',
                          'IgnoreReadViewGuard',
                          'IgnoreWriteViewGuard',
                          'KeepDisplayedItemOnKeyEdit',
                          'LocaleClearsDirtyDraft',
                          'RemoveSynchronousOwnerLock',
                          'RetryRepeatsWrite'},
 'DynamoDBLifecycle': {'AcceptRecreatedGeneration',
                       'CachedCondition',
                       'DirtyRollback',
                       'ForeignPut',
                       'IgnoreAllow',
                       'IgnoreDeny',
                       'MissingDropChildCleanup',
                       'MissingPutGenerationGuard'},
 'GCPStorageState': {'DeleteNonemptyBucket',
                     'DeniedBucketCreate',
                     'IgnoreActualOwner',
                     'IgnoreGenerationMatch',
                     'IgnoreStateBudget',
                     'ReadWrongEnvironment',
                     'ResetSequenceAfterDelete',
                     'ReuseGeneration'},
 'IAMManagedPolicies': {'AttachWithoutViewRefresh',
                        'CommitFailedCandidate',
                        'DeleteDefaultVersion',
                        'DetachWithoutViewRefresh',
                        'DropManagedDeny',
                        'IgnoreAggregateLimit',
                        'IgnorePolicyDeleteDependencies',
                        'IgnoreRoleDeleteAttachments',
                        'PartialDefaultRoleRefresh',
                        'ReuseDeletedVersionID',
                        'SkipVersionCap'},
 'KMSAliasCatalog': {'AliasAsTarget',
                     'BypassMACIntegrity',
                     'CrossRegionMutation',
                     'DirtyFailedCommit',
                     'FilterAfterLimit',
                     'IgnoreCursorAuthority',
                     'IgnoreCursorFilter',
                     'IgnoreCursorLimit',
                     'IgnoreCursorRevision',
                     'IgnoreGlobalCap',
                     'IgnorePerKeyCap',
                     'IgnoreWriteAcknowledgement',
                     'InclusiveResume',
                     'MissingContinuation',
                     'OmitAliasCreatePermission',
                     'OmitDeleteTargetPermission',
                     'OmitListPermission',
                     'OmitNewKeyCreatePermission',
                     'OmitNewKeyUpdatePermission',
                     'OmitOldKeyUpdatePermission',
                     'OmitRevisionAdvance',
                     'PublishPartialReadFailure',
                     'ReplaceCreationOnUpdate',
                     'StaleContinuationPosition'},
 'KMSAliasCrypto': {'AllowMidTransactionRetarget',
                    'AuthorizeAliasResource',
                    'BypassConcreteKeyDenial',
                    'ChargeNeighborCounter',
                    'DecryptChangesCounter',
                    'IgnoreCiphertextMismatch',
                    'IgnoreCounterAcknowledgement',
                    'MismatchBeforeAuthorization',
                    'OmittedDecryptUsesLiveAlias',
                    'PersistOnFailedCommit',
                    'PublishBeforeCommit',
                    'PublishOnFailedCommit',
                    'UseStaleAliasTarget'},
 'KMSAliasesViewEpoch': {'BypassRetiredListLife',
                         'DeleteWithoutExactConfirmation',
                         'IgnoreSameLifeListRevision',
                         'IgnoreSelectedTargetRevision',
                         'KeepDraftAfterAcknowledgedWrite',
                         'KeepFormAfterAcknowledgedWrite',
                         'LocaleClearsUnsavedDraft',
                         'ReplayWriteOnReadRetry',
                         'RetainRowsOnCurrentReadFailure',
                         'RetainTargetMetadataOnCancel',
                         'SubmitWithoutVerifiedTarget'},
 'KMSBootstrapTransaction': {'BypassActionPermission',
                             'BypassAliasPermission',
                             'BypassInvalidAdmission',
                             'BypassKeyPermission',
                             'BypassMissingPolicy',
                             'CommitAfterFailure',
                             'CommitWrongRegion',
                             'DiscardPeerCursor',
                             'OperationNoEffect',
                             'PersistCursorAtBootstrap',
                             'PersistDeniedBootstrap',
                             'PersistSchemaAtBootstrap',
                             'PublishBeforeCommit'},
 'KMSKeyState': {'MissingContextGuard',
                 'MissingEnabledDecryptGuard',
                 'MissingEnabledEncryptGuard',
                 'MissingEncryptionCeiling',
                 'MissingKeyBinding',
                 'MissingPermissionGuard',
                 'MissingRegionGuard',
                 'MissingTeamGuard'},
 'KMSProtocolAdmission': {'DropSigningIntent',
                          'IgnoreRequiredTarget',
                          'MaskIdentityOutage',
                          'ReadLivePolicyInsteadOfSnapshot'},
 'NativeIAMOwnership': {'LegacyAdoptsNativeRole'},
 'NativeWireProjection': {'AcceptBadValue',
                          'CollapseNullToZero',
                          'EncodeOmittedBad',
                          'IgnoreOmission',
                          'PublishErrorPrefix',
                          'ReverseFieldOrder'},
 'ObjectStore': {'MissingDeletionGuard'},
 'ProjectAuthority': {'AdoptUnboundResource',
                      'AllowOwnerRebinding',
                      'DefaultAllowUnknownPermission',
                      'PartialCommitOnRefusal',
                      'TrustClaimedProject',
                      'WriteDespiteDenial'},
 'ProviderActor': {'OperatorSelectionIgnored',
                   'ParticipantCapabilitiesSelection',
                   'ParticipantSelectionBypass',
                   'SelectedCredentialConfusion',
                   'UnauthenticatedAttachment',
                   'WireRoleSpoof'},
 'ProviderPath': {'CleanTail',
                  'DecodeAgain',
                  'DropActor',
                  'DropRawTail',
                  'EncodedProviderAllowed',
                  'MutateOriginalPath',
                  'UnknownFallsBack'},
 'RESTDeploymentSnapshot': {'MutableSnapshot'},
 'RESTProxyEventBoundary': {'AcceptMalformedQuery',
                            'DropBearerApplication',
                            'EmitRejectedEvent',
                            'FirstHeaderValueWins',
                            'FirstQueryValueWins',
                            'ForwardAWSSignature',
                            'ForwardLocalCredentials',
                            'IgnoreEncodedBudget',
                            'ReplaceBody',
                            'TemplateAsActualPath'},
 'RESTRouteMatching': {'AllowEmptyGreedy',
                       'BadRejectedScore',
                       'DropGreedySuffix',
                       'FirstDuplicateCaptureWins',
                       'IgnoreLiteral',
                       'LoseSpecificity',
                       'TruncateGreedy'},
 'S3Versions': {'CurrentOnlyDeletion'},
 'SQSConsoleEpoch': {'OmitReplyEpochGuard',
                     'OmitUnmountGuardAndEpochAdvance',
                     'RenderRawReceiptInRows',
                     'RetainReceiptsAcrossContextSwitch'},
 'SQSLifecycle': {'AcceptStaleReceipt',
                  'ChangeWithoutInflight',
                  'CrossScopeQueueDelete',
                  'DeleteWithoutCascade',
                  'FailedWriteChangesState',
                  'IdempotentCreateChangesState',
                  'ReceiptNotRotated',
                  'ReceiveAfterRetention',
                  'ReceiveBeforeDelay',
                  'SendWithoutParentCheck',
                  'UnauthorizedSend'},
 'SQSStorageBudget': {'BlockLegacyMaintenance',
                      'CommitPurgeOnFailedSend',
                      'DiscardOwnedLiveRows',
                      'IgnoreExpiredForeignCharge',
                      'OmitPayloadByteCap',
                      'OmitPhysicalRowCap',
                      'PurgeExpiredForeignRows'},
 'SSMParameterState': {'DoNotAdvanceVersion',
                       'IgnoreExplicitDeny',
                       'IgnoreOverwriteGuard',
                       'ReadWrongName',
                       'ReadWrongRegion'},
 'SakuraDiskAdmission': {'AcceptWrongMarker',
                         'CredentialInsteadOfExercise',
                         'DefaultOwnerMissing',
                         'DeniedMetadataDisclosure',
                         'DummyMarkerAsAuthority',
                         'EarlyLookupFault',
                         'FaultCommitsWrite',
                         'IgnoreFixedRealm',
                         'OperatorForcesOwner',
                         'OperatorRoleBypass',
                         'RealmFromHeader',
                         'UnsupportedReachesStore'},
 'SakuraDiskMetadata': {'AdoptReopenedOwner',
                        'CommitFailedCandidate',
                        'DeleteWrongID',
                        'IgnoreQuotaBoundary',
                        'MissingCreatedRow',
                        'ModifyPeerRows',
                        'ReturnPeerList',
                        'ReuseDeletedID',
                        'UpdateAdvancesAllocator',
                        'UpdateNeighbor'},
 'SakuraDisksViewEpoch': {'ACKStealsNavigation',
                          'CancelRetainsDraft',
                          'DropPublicationContextGuard',
                          'DropPublicationSequenceGuard',
                          'DropReadContextGuard',
                          'DropReadSequenceGuard',
                          'DropSynchronousTicket',
                          'DropWriteContextGuard',
                          'FailedReadPublishesMetadata',
                          'KeepDisplayOnNavigation',
                          'KeepDisplayOnScopeChange',
                          'KeepDraftOnACK',
                          'KeepFormOnACK',
                          'LocaleClearsDraft',
                          'ReadRetryResendsWrite',
                          'StaleFinallyClearsLoading',
                          'WrongDisplayedDisk'},
 'SakuraStartupAdmission': {'ConstructBeforeDatabase',
                            'CreateTokenBeforeCheck',
                            'CreateTokenWhenUnsafe',
                            'DefaultMissingScope',
                            'IgnoreInvalidScopeValue',
                            'IgnoreOrphanScope',
                            'OpenDatabaseBeforeCheck',
                            'OpenListenerBeforeCheck',
                            'OptInWithNonLoopback',
                            'OptInWithNonNumeric',
                            'OptInWithRemote',
                            'OptInWithoutScope',
                            'PermitUnsafeEnabled',
                            'RegisterDisabled',
                            'RejectValidEnabled',
                            'RejectValidOptIn',
                            'SkipEnabledRegistration',
                            'SkipEnabledSchema'},
 'SecretMetadataViewEpoch': {'AppendPreviousPage',
                             'ChildRequestsValue',
                             'ErrorFabricatesRows',
                             'LateCallbackAccepted',
                             'LocaleResetsQuery',
                             'NewReadKeepsOldRows',
                             'NextFilterContext',
                             'OldFinallyClearsNewLoading',
                             'ParentKeepsPriorReveal',
                             'RenderOldMetadata',
                             'RenderOldNativeError',
                             'ScopeCommitKeepsLoading',
                             'SkipPayloadValidation',
                             'UnmountWithoutCleanup'},
 'SecretVersionListing': {'AuthorityKeyBypass',
                          'AuthorizationBypass',
                          'DomainBypass',
                          'ExpiryBypass',
                          'FilterAfterLimit',
                          'FilterBindingBypass',
                          'GenerationBindingBypass',
                          'InclusiveResume',
                          'MissingNextToken',
                          'ReadWritesVersionState',
                          'RegionBindingBypass',
                          'SignatureBypass',
                          'StaleNextPosition'},
 'SecretsDisclosureChannels': {'DirectDeniedGetWriter',
                               'PrivateSinkGetsRaw',
                               'RawAccessorDenied',
                               'RawAccessorForMetadata',
                               'RetainRawAcrossContext'},
 'SecretsMutationRefresh': {'OmitAckFormExit',
                            'OmitFreshIntentToken',
                            'ReplayWriteOnReadRetry',
                            'RetainDraftOnAck'},
 'SecretsRevealEpoch': {'RetainVisibleValueOnUnmount', 'OmitReplyEpoch', 'OmitResponseArnBinding'},
 'SecretsVersionLifecycle': {'OmitCreatePermission',
                             'OmitReadGenerationBinding',
                             'OmitReadTeamBinding',
                             'OverwriteConflictingVersion',
                             'RetainDeletedVersions',
                             'RetainPreviousLabelOnPromote'},
 'StackOwnership': {'ReclaimDriftedResource'},
 'StartupTokenVisibility': {'OmittedCIGuard', 'OverwriteExistingToken', 'OmittedTTYGuard'},
 'LandingAccessAdmission': {'IgnoreHostBoundary',
                            'IgnoreOriginBoundary',
                            'MakeEveryPathPublic',
                            'RequireTokenForProductInformation',
                            'ServeNonReadMethod',
                            'ServeUnknownResource'},
 'LandingTopologyState': {'AcceptInvalidSelection',
                          'ClickSelectsDifferentNode',
                          'DrawInitialSelection',
                          'HideCanonicalHTMLOnRetire',
                          'LatePaintMutatesSurface',
                          'LeaveRetiredCanvasVisible',
                          'MountCapturesInitialSelection',
                          'ResetInitialFragmentSelectionOnMount',
                          'RevealUnsupportedCanvas',
                          'WrongDetailProjection',
                          'WrongProviderDefault'},
 'LoginInputIntent': {'FileCompletionIgnoresRevision', 'NonemptyDOMUsesControlledState', 'UnmountedFileCompletionPublishes', 'LocaleClearsIntent', 'LocaleInvalidatesCurrentFile', 'SubmitIgnoresBusy', 'CurrentFileErrorDiscarded', 'FlushDoesNotAdoptNativeValue', 'NativeAdoptionSkipsNewIntent', 'EmptyDOMReusesOldCredential', 'OldPasteSurvivesNewIntent', 'SubmitIgnoresFileGate', 'FocusSkipsNativeAdoption', 'KeyDownSkipsNativeAdoption'}}
REQUIRED_SOURCE_SCOPES = {'BedrockRuntimeAdmission': {'native/apple/main.swift', 'cmd/simulator/bedrock_flags.go', 'cmd/simulator/main.go', 'internal/aws/bedrock_runtime_messages.go', 'internal/inference/apple.go', 'internal/aws/ssm.go', 'internal/aws/bedrock_runtime.go', 'internal/aws/s3.go', 'internal/inference/ollama.go', 'internal/server/server.go', 'internal/server/bedrock_runtime.go', 'internal/server/sakura_provider.go', 'internal/inference/inference.go'}, 'ELBTargetLifecycle': {'internal/aws/elb_store.go', 'internal/aws/elb_dispatch.go', 'internal/aws/elb_firewall.go', 'internal/aws/elb_query.go', 'internal/aws/elb_target.go', 'internal/aws/elb_network.go', 'internal/aws/elb_instance.go', 'internal/aws/elb_tags.go', 'internal/aws/elb_cloudformation.go', 'internal/aws/apirouting/alb_headers.go', 'internal/aws/lambda_permissions.go', 'internal/aws/lambda_permissions_api.go', 'internal/aws/lambda_url.go', 'internal/aws/s3.go', 'internal/aws/ssm.go', 'internal/server/server.go'}, 'AppEngineTraffic': {'internal/gcp/appengine/internal.go', 'internal/gcp/appengine/deploy.go', 'internal/gcp/appengine/wsgi.py', 'internal/server/cloud_storage.go', 'tools/gcpmodels/appengine.py', 'internal/gcp/appengine/store.go', 'internal/gcp/appengine/apps.go', 'internal/gcp/storage/source.go', 'internal/gcp/appengine/services.go', 'internal/gcp/appengine/model.go', 'internal/gcp/appengine/openapi.go', 'internal/server/server.go', 'internal/gcp/appengine/engine.go', 'internal/gcp/appengine/firewall.go', 'internal/gcp/appengine/serve.go', 'internal/gcp/appengine/model.json'}, 'Route53AtomicBatch': {'internal/aws/s3.go', 'internal/aws/route53_http.go', 'internal/server/server.go', 'internal/aws/ssm.go', 'internal/aws/route53_store.go', 'internal/aws/route53_dispatch.go'}, 'CFNConditionAdmission': {'internal/aws/cloudformation.go',
                           'internal/aws/cloudformation_conditions.go',
                           'internal/aws/cloudformation_conditions_link.go',
                           'internal/aws/cloudformation_intrinsics.go'},
 'CFNConditionMemoDepth': {'internal/aws/cloudformation_conditions.go'},
 'CFNFinalCleanupACK': {'internal/aws/cloudformation.go',
                        'internal/aws/cloudformation_cleanup_ack_test.go'},
 'CFNPhysicalResourceACK': {'internal/aws/cloudformation.go',
                            'internal/aws/cloudformation_physical_delete_ack_test.go'},
 'DynamoDBConsoleEpoch': {'internal/server/web/app.js',
                          'tools/console/src/dynamodb.jsx',
                          'tools/console/src/main.jsx'},
 'KMSAliasCatalog': {'internal/aws/kms_aliases.go'},
 'KMSBootstrapTransaction': {'internal/aws/kms_aliases.go', 'internal/aws/kms_http.go'},
 'NativeWireProjection': {'internal/aws/wire_json_projection.go'},
 'RESTProxyEventBoundary': {'internal/aws/apirouting/event.go'},
 'RESTRouteMatching': {'internal/aws/apirouting/path.go'},
 'SakuraDiskAdmission': {'internal/sakura/provider.go',
                         'internal/sakura/apprun/apprun.go',
                         'internal/sakura/apprun/apprun_test.go',
                         'internal/sakura/apprun/configuration.go',
                         'internal/sakura/control/control.go',
                         'internal/sakura/objectstorage/manage.go',
                         'internal/sakura/objectstorage/objectkey/objectkey.go',
                         'internal/sakura/objectstorage/objectstorage_test.go',
                         'internal/sakura/objectstorage/s3.go',
                         'internal/sakura/objectstorage/s3_bucket.go',
                         'internal/sakura/objectstorage/s3_multipart.go',
                         'internal/sakura/objectstorage/s3_objects.go',
                         'internal/sakura/objectstorage/signature.go',
                         'internal/sakura/objectstorage/store.go',
                         'test/e2e/sakura_object_storage.py',
                         'internal/sakura/iaas/disk_http.go',
                         'internal/sakura/iaas/gate.go'},
 'SakuraDiskMetadata': {'internal/sakura/iaas/disk_store.go', 'rust/crates/core/src/schema.rs'},
 'SakuraDisksViewEpoch': {'internal/server/web/app.js',
                          'tools/console/src/main.jsx',
                          'tools/console/src/sakura-disks.jsx'},
 'SakuraStartupAdmission': {'cmd/simulator/main.go',
                            'cmd/simulator/sakura_flags.go',
                            'internal/server/sakura_provider.go',
                            'internal/server/server.go'},
 'SecretMetadataViewEpoch': {'internal/server/web/app.js',
                             'tools/console/src/secret_versions.jsx',
                             'tools/console/src/secrets-manager.jsx'},
 'SecretVersionListing': {'internal/aws/secret_http.go',
                          'internal/aws/secrets_manager_versions.go',
                          'internal/aws/secrets_manager_versions_http_test.go',
                          'internal/aws/secrets_manager_versions_test.go'},
 'LandingAccessAdmission': {'internal/server/access.go',
                            'internal/server/console_assets.go',
                            'internal/server/landing.go',
                            'internal/server/server.go',
                            'rust/crates/simulator/src/lib.rs',
                            'rust/crates/browser/src/lib.rs',
                            'rust/crates/wire/src/lib.rs',
                            'rust/crates/web/src/lib.rs'},
 'LandingTopologyState': {'internal/server/landing/landing.mjs',
                          'internal/server/landing/topology-canvas.mjs',
                          'internal/server/landing/topology-data.mjs'},
 'LoginInputIntent': {'tools/console/src/login.jsx', 'test/e2e/login_paste.py', 'test/console/login-native-input.test.mjs', 'internal/server/web/app.js', 'test/e2e/login_token_file.py'}}
# SNS obligations are fixed policy, not inferred from a mutable registry.
BASE_MODELS.update({'SNSLifecycle', 'SNSAdmission'})
BASE_INVARIANTS.update({'SNSAdmission': {'NoFIFOPublish',
                  'NoRegionMismatch',
                  'NoRejectedMutation',
                  'NoSuccessOnRefusal',
                  'NoUnauthorizedEffect',
                  'TypeOK'},
 'SNSLifecycle': {'DeleteRetryAcknowledged', 'ByteBudgetBounded',
                  'DeleteAckEmpty',
                  'DeliveryBudgetBounded',
                  'DurableAck',
                  'MessageCountBounded',
                  'NoDanglingDeliveredMessage',
                  'NoOrphans',
                  'PeerFrame',
                  'PublishRecipientsExact',
                  'TypeOK'}})
REQUIRED_MUTANTS.update({'SNSAdmission': {'AcceptUnknownOperation',
                  'BypassAuthorization',
                  'IgnoreAttributeAdmission',
                  'IgnoreDuplicateFields',
                  'IgnoreInitialization',
                  'IgnoreRegionBinding',
                  'IgnoreSigningScope',
                  'IgnoreValueAdmission',
                  'MutateAfterRejection',
                  'PermitFIFOPublication'},
 'SNSLifecycle': {'RejectAbsentDelete', 'AcknowledgeWithoutCleanup',
                  'DeletePeerSubscriptions',
                  'IgnoreByteBudget',
                  'IgnoreDeliveryBudget',
                  'IgnoreMessageCount',
                  'IgnoreWriteAcknowledgement',
                  'KeepDeletedDeliveries',
                  'KeepDeletedMessages',
                  'MissingTopicGuard',
                  'OmitDeliveryRows'}})
REQUIRED_SOURCE_SCOPES.update({'SNSAdmission': {'internal/aws/s3.go',
                  'internal/aws/sns.go',
                  'internal/aws/sns_admission_regression_test.go',
                  'internal/aws/ssm.go',
                  'internal/server/server.go'},
 'SNSLifecycle': {'internal/aws/sns_storage_regression_test.go',
                  'internal/aws/sns_store.go',
                  'internal/aws/sns_test.go',
                  'internal/server/server.go',
                  'internal/server/sns_test.go'}})

# Fixed obligations for the SNS service notification policy/generation model.
BASE_MODELS.add('SNSNotificationPolicyLifetime')
BASE_INVARIANTS['SNSNotificationPolicyLifetime'] = {
    'TypeOK',
    'SetAdmission',
    'SetRefusalPreservesStore',
    'NewGeneration',
    'EditKeepsGeneration',
    'PolicyBytesExact',
    'DeleteFrame',
    'PeerFrame',
    'GetReadback',
    'ReadsPreserveStore',
    'ResolverAdmission',
    'ResolverGeneration',
    'ResolverDecision',
    'CapturedCurrentGrant',
    'CaptureExact',
    'RestartPreservesStore',
}
REQUIRED_MUTANTS['SNSNotificationPolicyLifetime'] = {
    'SetOnMissingTopic',
    'SetOnFIFOTopic',
    'SkipSetIAM',
    'AcceptInvalidInput',
    'AcceptForeignARN',
    'AcknowledgeFailedCommit',
    'AcknowledgeCancellation',
    'AcknowledgeElapsedDeadline',
    'PersistRejectedInput',
    'ReuseAllocatorOnInsert',
    'ReplaceIdentityOnEdit',
    'ReidentifySameBytes',
    'ReidentifyRevocation',
    'ReidentifyRepair',
    'NormalizeDistinctAllowBytes',
    'LeavePolicyOnDelete',
    'ResetAllocatorOnDelete',
    'ClearPeerOnDelete',
    'DeleteOnFailedCommit',
    'LeakDeniedGetPolicy',
    'LoseSecondAllowOnRead',
    'TreatCallerAsInternal',
    'IgnoreLookupARN',
    'AcceptCorruptSavedRow',
    'IgnoreReadFailure',
    'ResolveMissingTopic',
    'ResolveFIFOTopic',
    'OmitDeniedRowGeneration',
    'PreferLeadingAllow',
    'PreferTrailingAllow',
    'TreatDenyAsAllow',
    'SynthesizeMissingGrant',
    'DenyMatchingServiceGrant',
    'ClearPolicyOnCorruptRead',
    'CaptureWrongGeneration',
    'AcceptPeerWithEqualGeneration',
    'ReuseCaptureAcrossRecreation',
    'UseRevokedCapture',
    'LosePolicyOnRestart',
    'LoseAllocatorOnRestart',
}
REQUIRED_SOURCE_SCOPES['SNSNotificationPolicyLifetime'] = {
    'internal/aws/sns.go',
    'internal/aws/sns_store.go',
    'internal/aws/sns_topic_policy.go',
    'internal/aws/sns_topic_policy_test.go',
}

# CodeCommit's native branch change and CodeStar Notifications delivery transaction.
BASE_MODELS.add('CodeStarBranchNotificationDelivery')
BASE_INVARIANTS['CodeStarBranchNotificationDelivery'] = {
    'ListReadFrame',
    'ListReadResult',
    'RetryEligibility',
    'TypeOK',
    'GitAdmission',
    'GitAtomicFailure',
    'GitCommitExact',
    'EventExact',
    'WorkerDecision',
    'AtMostOnce',
    'PublicationAtomic',
    'FailureHasNoPublication',
    'TargetRetirement',
    'PeerAndGitFrame',
    'RestartExact',
    'RuleChangeAtomic',
}
REQUIRED_MUTANTS['CodeStarBranchNotificationDelivery'] = {
    'TrustSyntheticProducer',
    'ReplaceExistingBranch',
    'SkipGitWriterIAM',
    'CommitStaleRef',
    'AcknowledgeFailedGitCommit',
    'AcknowledgeGitDeadline',
    'RequireDeveloperQueuePermission',
    'IgnoreBacklogCapacity',
    'RejectExactlyFullAdmission',
    'RequireCapacityWithoutMatchedRules',
    'IgnoreSourceRegion',
    'AdoptRecreatedSourceUUID',
    'CaptureDisabledRule',
    'IgnoreRuleEventFilter',
    'PersistRefOnFailedGit',
    'LeaveContentAfterRefusal',
    'CreateBranchWritesNewContent',
    'LoseSecondMatchedTarget',
    'AppendAfterGitRefusal',
    'MislabelNewRef',
    'MislabelAdvancedRef',
    'DropPreviousCommitFromUpdate',
    'AdoptNewQueueThroughStaleSubscription',
    'RefuseRepairedNewSubscription',
    'IgnoreRuleGeneration',
    'IgnoreSourceGenerationAtDelivery',
    'IgnoreTopicGeneration',
    'RebindRecreatedOwner',
    'IgnoreReplacedSubscription',
    'AdoptFirstRecreatedQueue',
    'AdoptSecondRecreatedQueue',
    'KeepDisabledRule',
    'PublishWithoutRecipients',
    'IgnoreInvalidCapturedTopology',
    'BypassCurrentSNSServiceGrant',
    'IgnoreFirstQueueDeny',
    'IgnoreSecondQueueDeny',
    'UseGitWriterQueueAuthority',
    'MixOwnerPolicyRevisions',
    'CancelInsteadOfDeferringDeniedGrant',
    'AcceptReadFault',
    'IgnoreReceiptFailure',
    'AcceptFailedWorkerCommit',
    'DeliverAfterWorkerDeadline',
    'SkipPublicationRollback',
    'PublishOnGrantRefusal',
    'SkipSecondQueue',
    'SkipSNSAudit',
    'SkipDurableReceipt',
    'DropPendingAfterDeniedQueue',
    'MarkPeerDelivered',
    'ClearOtherPendingTarget',
    'LeaveDeliveredIntentPending',
    'SkipRetryDelay',
    'RetryImmediately',
    'ReplayPreviouslyDeliveredTarget',
    'DropPendingOnRestart',
    'ForgetReceiptOnRestart',
    'DuplicateCommittedPublication',
    'PublishCompleteFrameDespiteTemporaryDeny',
    'RetainPendingAfterRuleUpdate',
    'RetainPendingAfterRuleDisable',
    'RetainPendingAfterRuleDelete',
    'LosePendingAfterFailedRuleChange',
    'ListClaimsForeignSelector',
    'RefuseSignedList',
    'RefuseServiceHintList',
    'ListWithoutActor',
    'ListAllowsUnsupportedSession',
    'ListDespiteWildcardDeny',
    'AllowRuleARNInsteadOfWildcard',
    'AcceptAnotherActorCursor',
    'AcceptAnotherRegionCursor',
    'AcceptAnotherFilterCursor',
    'IgnorePageLimit',
    'IgnoreInvalidListFilter',
    'ReturnWrongFilter',
    'IgnoreDistinctFilterGroup',
    'RepeatRowAfterCursor',
    'ListMalformedWire',
    'ListWithoutStore',
    'ListForeignRule',
    'HideDisabledRule',
    'ListDeletedRule',
    'LimitListToRuleOwner',
    'IntersectRepeatedFilterValues',
    'RejectMatchingScopedCursor',
    'ClearPendingOnDeniedList',
    'LosePriorReceiptOnInvalidList',
    'DeleteRuleDuringList',
}
REQUIRED_SOURCE_SCOPES['CodeStarBranchNotificationDelivery'] = {
    'internal/aws/catalog/codecommit_content.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/codestarnotifications/rules.go',
    'internal/aws/codestarnotifications/store.go',
    'internal/aws/codestarnotifications/outbox.go',
    'internal/aws/codestarnotifications/delivery.go',
    'internal/aws/notification_gateway.go',
    'internal/aws/sns_topic_policy.go',
    'internal/aws/sns_sqs_fanout.go',
    'internal/server/server.go',
    'internal/aws/notification_delivery_test.go',
    'internal/aws/codestarnotifications/list.go',
    'internal/aws/s3.go',
    'internal/aws/ssm.go',
    'internal/aws/notification_gateway_test.go',
}

# Asynchronous read and write receipts in the notification rule Console.
BASE_MODELS.add('NotificationRuleConsole')
BASE_INVARIANTS['NotificationRuleConsole'] = {
    'TypeOK',
    'ReadFrame',
    'CanceledRead',
    'ScopeReset',
    'LateWriteFrame',
    'WriteLock',
    'AckState',
    'SavedState',
    'RecoveryState',
    'ExactReplay',
}
REQUIRED_MUTANTS['NotificationRuleConsole'] = {
    'AcceptRetiredReadSameMount',
    'AcceptPriorPrincipalSameTicket',
    'ShowDeniedRead',
    'ShowForeignDetailARN',
    'PublishMalformedRead',
    'PublishFailedRead',
    'ShowDetailBForA',
    'DiscardFirstPageWhileAppending',
    'LeaveCanceledReadActive',
    'CarryFormerRenderedData',
    'CarryFormerCreateToken',
    'CarryFormerPayload',
    'CarryPriorUnknownCreate',
    'PublishLateWriteOnNewScope',
    'StartWhileWriteInFlight',
    'StartBeforeDurableRead',
    'StartDuringKnownUncertainty',
    'StartDuringUnknownCreate',
    'TreatSuccessAckAsVerified',
    'TreatLostWriteAsAcknowledged',
    'TrustMalformedAcknowledgement',
    'ForgetPriorCreateOnRejectedRetry',
    'InventARNForUnknownCreate',
    'LoseKnownAffectedARN',
    'LoseTypedCreateARN',
    'VerifyDeleteWhenRuleSurvives',
    'VerifyDeleteOnReadFailure',
    'VerifyWrongSavedFields',
    'VerifySiblingARN',
    'VerifyMissingUpdate',
    'VerifyDeniedReadback',
    'OverrideUnknownCreateWithMatchedName',
    'RecoverFromList',
    'RecoverFromOtherARN',
    'RecoverFromSibling404',
    'RecoverFromDenied',
    'RecoverFromFailure',
    'RefuseExactKnown404',
    'CallRecoveryAConfirmedWrite',
    'ReplayAutomatically',
    'ReplayAlteredBody',
    'ReplayAlteredToken',
    'ReplayInOtherScope',
    'RepeatKnownWriteInsteadOfRefresh',
    'DiscardExplicitRetry',
    'GenerateFreshTokenForRetry',
    'ReserializeNewBodyForRetry',
    'KeepPreviouslyAllowedPageAfterDenial',
    'ClearCurrentViewOnObsoletePageDenial',
    'ClearAuthorizedPageOnRetryableError',
    'RetainDeniedContinuationToken',
    'KeepObsoleteRowsButClearDeniedCursor',
    'LeaveKnownRecoveryLocked',
    'LeaveVerifiedWriteLocked',
    'LeaveDefiniteRejectionLocked',
    'ReuseOldCreateTokenForNewCommand',
    'ReuseOldBodyForNewCommand',
    'RenderDeniedAsAuthoritativeEmpty',
    'TreatDeniedContinuationAsCompleted',
    'TreatAuthorizedEmptyAsUnavailable',
}
REQUIRED_SOURCE_SCOPES['NotificationRuleConsole'] = {
    'tools/console/src/codestar-notifications.jsx',
    'tools/console/src/codestar-notifications.mjs',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/main.jsx',
    'internal/server/web/app.js',
    'internal/server/server.go',
}

# STS guard lifecycle requirements. Existing service requirements stay intact.
BASE_MODELS.add('STSSessionLifecycle')
BASE_INVARIANTS['STSSessionLifecycle'] = {'UseRequiresAllGuards', 'IssueRequiresAllGuards', 'TypeOK'}
REQUIRED_MUTANTS['STSSessionLifecycle'] = {'SkipChain',
 'SkipExpiry',
 'SkipExternal',
 'SkipGeneration',
 'SkipPermission',
 'SkipSignature',
 'SkipTenant',
 'SkipTrust'}
REQUIRED_SOURCE_SCOPES['STSSessionLifecycle'] = {'internal/aws/cloudformation.go',
 'internal/aws/iam_managed_query.go',
 'internal/aws/iam_query.go',
 'internal/aws/iam_roles.go',
 'internal/aws/ssm.go',
 'internal/aws/sts.go',
 'internal/aws/sts_credentials.go',
 'internal/aws/sts_roles.go',
 'internal/aws/sts_signature.go',
 'internal/server/access.go',
 'internal/server/access_sdk.go',
 'internal/aws/s3.go',
 'internal/aws/s3_native_signature.go',
 'internal/aws/ec2_instance_api.go'}


# Synchronous local CloudFormation event/history requirements.
BASE_MODELS.add('CFNEventHistory')
BASE_INVARIANTS['CFNEventHistory'] = {'CleanupAfterAllWrites',
 'CursorScoped',
 'EventParentExists',
 'FailureAtomic',
 'HistoryTracksLatest',
 'LatestDeletedRetained',
 'LivePeerPreserved',
 'NextCursorExact',
 'NoUnauthorizedDisclosure',
 'PageExact',
 'PendingFrameUnchanged',
 'ReadSnapshotUnchanged',
 'ResolvedGenerationExact',
 'RetentionBound',
 'SuccessfulLifecycleExact',
 'TypeOK'}
REQUIRED_MUTANTS['CFNEventHistory'] = {'AcknowledgeBeforeFinalWrites',
 'IgnoreCursorBound',
 'LeaveOrphanEvents',
 'PruneLiveHistory',
 'PublishFailedTransaction',
 'PublishPending',
 'ResolveDeletedByName',
 'ReturnFirstRowCursor',
 'ReversePageOrder',
 'SkipAuthorization',
 'SkipCursorGeneration',
 'SkipDeletedCountACK',
 'SkipEventWriteACK',
 'SkipHistoryWriteACK',
 'SkipRegion',
 'SkipSelectedHistoryACK'}
REQUIRED_SOURCE_SCOPES['CFNEventHistory'] = {'internal/aws/cloudformation.go',
 'internal/aws/cloudformation_events.go',
 'internal/aws/cloudformation_events_cleanup_order_test.go',
 'internal/aws/cloudformation_delete_token.go',
 'internal/aws/cloudformation_template.go',
 'internal/aws/cloudformation_template_test.go',
 'internal/aws/cloudformation_events_test.go'}


# WAF ordered evaluation and association authorization are mandatory.
BASE_MODELS.add('WAFRequestEvaluation')
BASE_INVARIANTS['WAFRequestEvaluation'] = {'CountContinues',
 'FirstTerminatingRuleWins',
 'NoAssociationOrphans',
 'TypeOK',
 'UnassociatedAllows'}
REQUIRED_MUTANTS['WAFRequestEvaluation'] = {'CountTerminates',
 'DeleteACLOfBalancer',
 'DeleteAssociatedACL',
 'DeleteAssociatedStage',
 'EarlyDefault',
 'KeepAssociationOfDeletedBalancer',
 'ReversedOrder'}
REQUIRED_SOURCE_SCOPES['WAFRequestEvaluation'] = {'formal/WAFRequestEvaluation.md',
 'go.mod',
 'go.sum',
 'internal/aws/apigateway_deployments.go',
 'internal/aws/apigateway_dispatch.go',
 'internal/aws/apigateway_invoke.go',
 'internal/aws/apigateway_store.go',
 'internal/aws/elb_target.go',
 'internal/aws/s3.go',
 'internal/aws/ssm.go',
 'internal/aws/wafv2_dispatch.go',
 'internal/aws/wafv2_http.go',
 'internal/aws/wafv2_match.go',
 'internal/aws/wafv2_store.go',
 'internal/aws/wafv2_types.go',
 'internal/server/server.go'}
BASE_MODELS.add('WAFAssociationAuthorization')
BASE_INVARIANTS['WAFAssociationAuthorization'] = {'CheckedAssociationStable',
 'DeniedLeavesState',
 'NoUnauthorizedDelete',
 'NoUnauthorizedRead',
 'StagePermissionRequired',
 'TypeOK'}
REQUIRED_MUTANTS['WAFAssociationAuthorization'] = {'AllowPrivateACL',
 'AllowPrivateDelete',
 'ReleaseBeforeUse',
 'SkipStagePermission',
 'WriterIgnoresTransaction'}
REQUIRED_SOURCE_SCOPES['WAFAssociationAuthorization'] = {'internal/aws/wafv2_http.go', 'internal/aws/wafv2_store.go'}
# A rate-based rule decides by the requests of the window before its last check.
BASE_MODELS.add('WAFRateLimit')
BASE_INVARIANTS['WAFRateLimit'] = {'CountsAreRequests', 'DecisionFollowsWindow', 'OldCountsGo', 'TypeOK'}
REQUIRED_MUTANTS['WAFRateLimit'] = {'CountForNewRule',
 'CountPresentSlot',
 'ForgetRefused',
 'KeepCountsOfOldRule',
 'NeverPurge',
 'PurgeInsideWindow',
 'RefuseAtLimit',
 'ShareCounts',
 'ShortWindow'}
REQUIRED_SOURCE_SCOPES['WAFRateLimit'] = {'internal/aws/wafv2_match.go',
 'internal/aws/wafv2_rate.go',
 'internal/aws/wafv2_store.go',
 'internal/aws/wafv2_types.go'}

# AWS CloudShell has one machine, for the person who opened it.
BASE_MODELS.add('CloudShellEnvironment')
BASE_INVARIANTS['CloudShellEnvironment'] = {'CredentialsEnd',
 'NothingLeft',
 'OneMachine',
 'OnlyTheOpener',
 'TypeOK',
 'UseKeepsMachine'}
REQUIRED_MUTANTS['CloudShellEnvironment'] = {'AttachToAnother',
 'CallWithoutPermission',
 'CleanLeavesFiles',
 'CredentialsOutliveMachine',
 'CredentialsOutliveSignIn',
 'IssueWithoutPermission',
 'JoinAnother',
 'StartWhileAlive',
 'StopAnother',
 'TakeWhileInUse',
 'UseWithoutCheck'}
REQUIRED_SOURCE_SCOPES['CloudShellEnvironment'] = {'internal/aws/cloudshell.go',
 'internal/aws/cloudshell_machine_unix.go',
 'internal/aws/cloudshell_setup.sh',
 'internal/aws/cloudshell_terminal.go',
 'internal/aws/ec2_cloudformation_runtime_unix.go',
 'internal/aws/ec2_instance_api.go',
 'internal/aws/ec2_metadata_service_unix.go',
 'internal/aws/ec2_network_actor.go',
 'internal/aws/sts_credentials.go',
 'internal/aws/sts_terminal_binding.go',
 'internal/server/cloudshell.go',
 'internal/server/console_handoff.go',
 'internal/server/terminal_channel.go',
 'internal/workload/guestvm/prepare.go',
 'tools/console/src/cloudshell-client.mjs',
 'tools/console/src/cloudshell.jsx'}

# EC2 revokes an ingress rule of a stack while its virtual machine runs.
BASE_MODELS.add('StackIngressRevocation')
BASE_INVARIANTS['StackIngressRevocation'] = {'ChangeIsAlone', 'ConnectionNeedsRule', 'FailedChangesNothing',
 'NetworkSurvives', 'RevokedRuleIsGone', 'TypeOK'}
REQUIRED_MUTANTS['StackIngressRevocation'] = {'AnswerWithoutChange',
 'ChangeDuringFrame',
 'DecideOnEachFrame',
 'DryRunChanges',
 'FrameBeforeLeaseFollows',
 'LeaseKeepsRule',
 'OpenFromStaleLease',
 'OpenWithoutRule'}
REQUIRED_SOURCE_SCOPES['StackIngressRevocation'] = {'internal/aws/catalog/vpc_security_group_rules.go',
 'internal/aws/ec2_cloudformation_runtime_unix.go',
 'internal/aws/ec2_endpoint_network.go',
 'internal/aws/ec2_guest_attachment.go',
 'internal/aws/ec2_network.go',
 'internal/aws/ec2_network_actor.go',
 'internal/aws/ec2_vm_nic_unix.go',
 'internal/workload/guesttcp/http_probe_observation.go',
 'internal/workload/guesttcp/owned_probe_attachment.go',
 'internal/workload/guesttcp/owned_probe_session.go'}

# The DB instance of a stack is available when its virtual machine reports the engine.
BASE_MODELS.add('RDSStackDatabase')
BASE_INVARIANTS['RDSStackDatabase'] = {'AvailableIsReported', 'CompleteHasDatabase', 'NothingOutlivesStack',
 'SettingsStayPrivate', 'StackOwnsDatabase', 'TypeOK'}
REQUIRED_MUTANTS['RDSStackDatabase'] = {'CompleteWithoutEngine',
 'KeepDatabase',
 'RemoveBeforeMachine',
 'ReportBeforeEngine',
 'ReportOfOtherMachine',
 'RequestChangesStackDatabase',
 'SettingsAfterReport',
 'SettingsForOtherMachine'}
REQUIRED_SOURCE_SCOPES['RDSStackDatabase'] = {'internal/aws/catalog/rds_instances.go',
 'internal/aws/catalog/rds_stack.go',
 'internal/aws/ec2_cloudformation_runtime_unix.go',
 'internal/aws/ec2_metadata_service_unix.go',
 'internal/aws/rds_cloudformation.go',
 'internal/aws/rds_stack_engine.go'}

# Preserve the WAF association-incarnation frame, including same-ACL replacement.
BASE_MODELS.add('CFNWAFBinding')
BASE_INVARIANTS['CFNWAFBinding'] = {
    'TypeOK', 'CreateRequiresEmptyStage', 'AdmissionRequired', 'CreateComplete', 'RefusalAtomic',
    'ChangedBindingLosesReceipt', 'RemovedBindingLosesReceipt', 'NativeRetryKeepsReceipt',
    'CleanupPreservesNative', 'CleanupComplete', 'CapabilitiesMatch',
}
REQUIRED_MUTANTS['CFNWAFBinding'] = {
    'AdmitUnsupported', 'AdmitBadLink', 'AdmitDenyStage', 'AdmitDenyACL', 'AdmitCancel', 'AdmitFault',
    'AdoptOccupiedStage', 'DropCreateReceipt', 'KeepReceiptAfterMove', 'KeepReceiptAfterUnbind',
    'LoseReceiptOnNativeRetry', 'IgnoreReplacementReceipt', 'KeepDeletedStack', 'PartialRefusal',
    'OmitAdvertisedAssociation', 'AdvertiseUnknownKind', 'HideWAFSupport',
}
REQUIRED_SOURCE_SCOPES['CFNWAFBinding'] = {
    'internal/aws/wafv2_cloudformation.go', 'internal/aws/cloudformation.go',
    'internal/aws/cloudformation_validate.go', 'internal/aws/cloudformation_conditions_link.go',
    'internal/aws/s3_cloudformation.go', 'internal/aws/iam_cloudformation.go', 'internal/server/server.go',
}

# Bounded local CloudFormation SSM snapshot requirements.
BASE_MODELS.add('CFNParameterSnapshot')
BASE_INVARIANTS['CFNParameterSnapshot'] = {'AdmissionExact',
 'AuthorizeEveryKeyBeforeRead',
 'CompletePublication',
 'ConditionsUseResolvedValues',
 'KeysPreserved',
 'NoEarlyWrites',
 'NoFailedWrites',
 'OneAtomicSnapshot',
 'RefsUseResolvedValues',
 'ReplayIdentityExact',
 'ReplayNoSourceRead',
 'ReplayPreservesStack',
 'SnapshotFrozen',
 'TypeOK',
 'ValidInputsPublish',
 'ValidateBeforeRead'}
REQUIRED_MUTANTS['CFNParameterSnapshot'] = {'AcceptMismatchedToken',
 'AcceptNonStringSource',
 'AuthorizeOnlyFirstKey',
 'ConditionsUseKeys',
 'LeakWritesOnReadFailure',
 'OmitEvents',
 'RefreshAtCommit',
 'RefsUseKeys',
 'ReplayReadsAgain',
 'SkipInputValidation',
 'SkipPlanValidation',
 'SkipReplayAuthorization',
 'StoreValuesAsKeys',
 'TearSnapshot',
 'ValidateResolvedValueAsKey'}
REQUIRED_SOURCE_SCOPES['CFNParameterSnapshot'] = {'internal/aws/cloudformation.go',
 'internal/aws/cloudformation_conditions.go',
 'internal/aws/cloudformation_ssm_parameters.go'}

BASE_MODELS.add('ConsoleHandoff')
BASE_INVARIANTS['ConsoleHandoff'] = {'LogoutRejectsReplay', 'TypeOK', 'RedeemRequiresFreshParent', 'OperatorRefused', 'ExactDestination', 'ParentLifetimeBound', 'AttemptConsumesCode', 'UseRequiresFreshAuthority', 'SDKAuthorityPreserved', 'UnrelatedSessionsPreserved', 'OneTimeRedemption', 'TerminalRequiresRelay'}
REQUIRED_MUTANTS['ConsoleHandoff'] = {'SkipParameter', 'RevokeSDK', 'SkipRedeemExpiry', 'SkipUseGeneration', 'CachePolicy', 'ExtendHandoff', 'SkipRedeemGeneration', 'SkipCookie', 'SkipRegion', 'SkipBrowserExpiry', 'ReuseCode', 'SkipAction', 'SkipRedeemParent', 'RevokePeer', 'KeepLoggedOutCookie', 'ExtendBrowser', 'IgnoreConsumedCode', 'SkipUseParent', 'GrantBrowserSDK', 'AllowOperator', 'CrossKindAction', 'SkipRelay'}
REQUIRED_SOURCE_SCOPES['ConsoleHandoff'] = {'internal/aws/sts_terminal_binding.go', 'internal/aws/ec2_read.go', 'internal/aws/ssm_sessions.go', 'internal/server/terminal_channel.go', 'internal/websocket/websocket.go', 'internal/server/terminal_handoff.go', 'internal/server/console_instance_handoff_test.go', 'internal/server/console_handoff.go', 'internal/aws/sts_credentials_test.go', 'internal/server/console_handoff_test.go', 'internal/server/access.go', 'internal/aws/sts_roles.go', 'internal/aws/sts_credentials.go', 'internal/server/server.go', 'internal/aws/ssm.go'}


# Bounded opt-in Lambda response and UI request-lifetime disclosure contract.
BASE_MODELS.add('LambdaLogTailDisclosure')
BASE_INVARIANTS['LambdaLogTailDisclosure'] = {'TypeOK', 'DisplayCurrent', 'DisplayHasResponse', 'TailBound', 'ResponseAuthorized', 'ResponseSync', 'ResponseOptIn'}
REQUIRED_MUTANTS['LambdaLogTailDisclosure'] = {'AcceptOldEpoch', 'SkipOptIn', 'KeepOnEpoch', 'KeepOnUnmount', 'AcceptUnmounted', 'KeepOnContext', 'SkipSync', 'SkipInvokePermission', 'SkipTailCap', 'SkipContextInvalidation', 'DisplayWithoutResponse'}
REQUIRED_SOURCE_SCOPES['LambdaLogTailDisclosure'] = {'internal/workload/python/bootstrap.py', 'internal/workload/python/runtime_log_tail_test.go', 'internal/aws/lambda_log_tail_test.go', 'tools/console/src/lambda-invoke.mjs', 'internal/server/server.go', 'test/e2e/lambda_log_tail_console.py', 'test/console/lambda-invoke.test.mjs', 'internal/server/lambda_test.go', 'internal/server/web/app.js', 'internal/aws/lambda.go', 'internal/workload/python/runtime.go', 'internal/workload/python/library.go', 'internal/workload/python/compile_library.py', 'tools/console/src/lambda.jsx', 'rust/crates/python/src/lib.rs', 'rust/crates/python/src/native.rs', 'rust/crates/python/src/tree.rs', 'rust/crates/python/src/wasi.rs'}

IDENTIFIER = re.compile(r'^[A-Za-z][A-Za-z0-9_]*$')

# TLC1.7.4 ModelConfig.ALL_KEYWORDS. A directive cannot masquerade as a
# user invariant even when placed on the same physical CFG line.
CFG_KEYWORDS = {'CONSTANT', 'CONSTANTS', 'CONSTRAINT', 'CONSTRAINTS',
                'ACTION_CONSTRAINT', 'ACTION_CONSTRAINTS', 'INVARIANT', 'INVARIANTS',
                'INIT', 'NEXT', 'VIEW', 'SYMMETRY', 'SPECIFICATION', 'PROPERTY',
                'PROPERTIES', 'TYPE', 'TYPE_CONSTRAINT', 'CHECK_DEADLOCK'}


# Native instance profile membership, admission and retained-generation contract.
BASE_MODELS.add('IAMInstanceProfiles')
BASE_INVARIANTS['IAMInstanceProfiles'] = {'AttachmentAuthority', 'SingleRole', 'ProfileGenerationGuard', 'TypeOK', 'FailureFrame', 'PassRoleRequired', 'FreshProfileIdentity', 'PeerFrame', 'RemovalExact', 'RoleGenerationGuard', 'AuthorizationRequired'}
REQUIRED_MUTANTS['IAMInstanceProfiles'] = {'IgnorePassRole', 'RemovePeerMembership', 'DeletePopulatedProfile', 'BindWrongProfileGeneration', 'ReuseProfileIdentity', 'IgnoreProfileGeneration', 'DeleteAttachedRole', 'IgnoreRoleGeneration', 'AllowMultipleRoles', 'BindWrongRoleGeneration', 'IgnoreActionAuthorization', 'CommitStorageFailure'}
# Pin the independently reviewed key-metadata obligations before reading the registry.
BASE_MODELS.add('IAMAccessKeyMetadata')
BASE_INVARIANTS['IAMAccessKeyMetadata'] = {
    'TypeOK', 'RefusalPreservesState', 'AuthorizationRequired', 'UpdateOwnKey',
    'UserKeyQuota', 'OwnedKeyState',
}
REQUIRED_MUTANTS['IAMAccessKeyMetadata'] = {
    'WrongOwner', 'AuthorizationOmitted', 'KeyQuotaOmitted',
}
REQUIRED_SOURCE_SCOPES['IAMAccessKeyMetadata'] = {'internal/aws/iam_access_keys.go', 'internal/aws/iam_access_keys_test.go', 'internal/aws/iam_query.go', 'internal/server/iam_native_test.go', 'internal/server/server.go', 'internal/server/web/app.js', 'tools/console/bundle-digests.json', 'tools/console/bundle-inputs.json', 'tools/console/src/iam-access.jsx', 'tools/console/src/iam-client.js', 'tools/console/src/iam.jsx'}
REQUIRED_SOURCE_SCOPES['IAMInstanceProfiles'] = {'internal/aws/iam_query.go', 'internal/aws/iam_roles.go', 'internal/server/server.go', 'internal/aws/iam_instance_profiles_query.go', 'internal/aws/iam_instance_profiles.go'}

# Local SecureString storage and disclosure on the private SDK transport.
BASE_MODELS.add('SSMSecureString')
BASE_INVARIANTS['SSMSecureString'] = {
    'TypeOK', 'PrivateStartup', 'OriginalKey', 'PrivateEndpoint', 'SealedStorage',
    'MaskedOverview', 'DefaultRead', 'AuthorizedPlaintext', 'CurrentSelection',
    'EditablePlaintext',
}
REQUIRED_MUTANTS['SSMSecureString'] = {
    'AllowRemote', 'IgnoreStoredKey', 'PublishEarly', 'PlainWrite', 'DisplayCiphertext',
    'ImplicitDecrypt', 'IgnoreKeyDenial', 'AcceptStale', 'EditCiphertext',
}
REQUIRED_SOURCE_SCOPES['SSMSecureString'] = {
    'cmd/simulator/local_sdk.go', 'cmd/simulator/local_sdk_test.go', 'cmd/simulator/main.go',
    'internal/aws/parameters.go', 'internal/aws/ssm.go', 'internal/aws/ssm_secure.go',
    'internal/aws/ssm_secure_test.go', 'internal/server/sakura_provider.go',
    'internal/server/server.go', 'internal/server/web/app.js', 'test/e2e/check.py',
    'tools/console/bundle-digests.json', 'tools/console/bundle-inputs.json',
    'tools/console/src/main.jsx',
}


# Bounded guest-command observation/ownership policy; no runtime refinement claim.
BASE_MODELS.add('GuestCommandLifecycle')
BASE_INVARIANTS['GuestCommandLifecycle'] = {'TerminalPublicationEvidence', 'TypeOK', 'AbandonDoesNotStop', 'RejectedCannotRun', 'StaleAbandonFrame', 'StartingAbortDefersCleanup', 'PollBound', 'UnsentCloses', 'CorrelationGuard', 'ExitEvidence', 'QuarantineSticky', 'NoClosedAdmission', 'TerminalObservationsSticky', 'CleanupOnlyPossible', 'StartEvidence', 'ExclusiveAdmission', 'CleanupRequired'}
REQUIRED_MUTANTS['GuestCommandLifecycle'] = {'PublishPendingAsExit', 'PretendAbandonStopsGuest', 'IgnorePollCorrelation', 'ResetClosedOnResolution', 'DiscardExitEvidence', 'IgnoreStartCorrelation', 'InventCleanupForRejected', 'CleanupBeforeClassification', 'IgnorePollBudget', 'ReuseUnsentTransport', 'RetargetStaleAbandon', 'IgnoreStartingAbort', 'OmitCleanup', 'RejectMayRun', 'AllowConcurrentStart', 'AcceptLatePoll', 'AdmitAfterClose'}
REQUIRED_SOURCE_SCOPES['GuestCommandLifecycle'] = {'internal/workload/qga/protocol.go', 'internal/workload/guestcommand/driver.go', 'internal/workload/qga/client.go'}


BASE_MODELS.add('CFNNativeIAMTransaction')
BASE_INVARIANTS['CFNNativeIAMTransaction'] = {'FailureAtomic', 'SingleRole', 'PendingFrame', 'PeerFrame', 'FinalCleanupACK', 'TypeOK', 'ZeroPolicyImplicitDeny', 'RequestedStateACK', 'AdmissionSound'}
REQUIRED_MUTANTS['CFNNativeIAMTransaction'] = {'BypassSupported', 'PublishPendingWrite', 'CommitPeerMutation', 'BypassRoleGeneration', 'BypassActionAllowed', 'SkipCapturedIdentity', 'BypassCanonicalOwner', 'SkipRequestedMetadata', 'SkipRequestedPolicies', 'SkipFinalPhysicalACK', 'TrustObservedFingerprint', 'BypassPassAllowed', 'BypassNoExternalDependency', 'CommitRefusal', 'SkipRequestedMembership', 'BypassProfileGeneration', 'BypassNative'}
REQUIRED_SOURCE_SCOPES['CFNNativeIAMTransaction'] = {'internal/aws/iam_policy_cloudformation.go', 'internal/aws/cloudformation_conditions_link.go', 'internal/aws/s3_cloudformation.go', 'internal/aws/iam_instance_profiles.go', 'internal/aws/iam_roles.go', 'internal/aws/cloudformation.go', 'internal/aws/iam_cloudformation.go'}

BASE_MODELS.add('IAMBuiltinPinTransaction')
BASE_INVARIANTS['IAMBuiltinPinTransaction'] = {'NormalRequestCompletes', 'AdmissionSound', 'RetiredRoleFinalACK', 'PinPreserved', 'CustomerFrame', 'PendingFrame', 'AggregateExact', 'RequestedStateACK', 'FailureAtomic', 'TypeOK', 'RequestedAttachmentACK'}
REQUIRED_MUTANTS['IAMBuiltinPinTransaction'] = {'AdoptObservedAttachmentAndAggregate', 'TrustObservedPin', 'SkipFinalRecords', 'BypassInitialPinValid', 'ChangeSameNameCustomer', 'PinBeforeEventsOnly', 'SkipPinValidation', 'BypassReadOnly', 'CommitRefusal', 'RejectNormalDetach', 'PublishPendingWrite', 'PinOnlyWhileRoleLive', 'SkipRequestedEdges', 'BypassFreshRole', 'SkipRoleFrame', 'SkipExactAggregate', 'SkipRetiredCFNRequestedPin', 'PinOnlyWhileAttached', 'BypassAuthorized', 'ForgetNativeDetachedTarget', 'TrustObservedEdges'}
REQUIRED_SOURCE_SCOPES['IAMBuiltinPinTransaction'] = {'internal/aws/iam_cloudformation.go', 'internal/aws/s3_cloudformation.go', 'internal/aws/cloudformation.go', 'internal/aws/iam_managed.go', 'internal/aws/iam_builtin.go', 'internal/aws/iam_managed_query.go', 'internal/aws/iam_roles.go'}


BASE_MODELS.add('DurableGuestLease')
BASE_INVARIANTS['DurableGuestLease'] = {'ObservationEvidence', 'AuthoritativeObservation', 'ReadFence', 'ExternalOutsideTransaction', 'BackendDuplicateSuppression', 'BackendImmutableMapping', 'CrashDurability', 'RetainedBudget', 'FailedACKRetainsPending', 'BackendMonotone', 'IntentBeforeDispatch', 'CASFence', 'PendingInvisible', 'NoReplacement', 'TombstoneRetained', 'NoRedispatch', 'ObservationEnvelopeExact', 'BackendPayloadIdentity', 'CleanupSurvivesProfile', 'TypeOK', 'NoFalseStopped', 'UnknownNeverRetires', 'RetainedLeaseUnique', 'AdmissionCurrentRows'}
REQUIRED_MUTANTS['DurableGuestLease'] = {'SkipReadFence', 'IgnorePrimaryQuota', 'SkipObservedAction', 'EchoRequestedEnvelopeState', 'SkipObservedLease', 'SkipReadLease', 'AcceptConflictingPayload', 'SkipObservedLeaseBinding', 'RequireRecreatedProfileForCleanup', 'AliasBackendMapping', 'OmitDurableIntentWrite', 'IgnoreRetainedQuota', 'SkipReadOp', 'DispatchUncommitted', 'RepeatBackendEffect', 'ReplaceLiveRecord', 'ReplaceRetiredRecord', 'ReplayAfterReopen', 'LoseDBOnReopen', 'SkipObservedOp', 'SkipObservedState', 'ResumeStaleBackendEffect', 'SkipNonemptyObservedLease', 'SkipObservedFence', 'StaleAdmissionSnapshot', 'AliasRetiredLease', 'SkipReadOwner', 'EchoRequestAsObservation', 'ObserveInsideTransaction', 'PublishRollback', 'IgnoreCAS', 'AcknowledgeFailedWrite'}
REQUIRED_SOURCE_SCOPES['DurableGuestLease'] = {'internal/aws/ec2_guest_lease.go', 'internal/workload/guestlease/lease.go'}


BASE_MODELS.add('SSMDurableCommands')
BASE_INVARIANTS['SSMDurableCommands'] = {'AllTargets', 'BackendDeduplication', 'BackendLeaseFence', 'CASFence', 'CompleteEvidence', 'CrashDurability', 'ExactObservation', 'ImmutableIdentity', 'IntentBeforeDispatch', 'NoRedispatch', 'RestartNoDispatch', 'ScopedPagination', 'SnapshotImmutable', 'TerminalImmutable', 'TypeOK'}
REQUIRED_MUTANTS['SSMDurableCommands'] = {'AnyTargetSuccess', 'BackendDuplicateEffect', 'BackendIgnoresLease', 'CrashLosesIntent', 'DispatchBeforeCommit', 'LivePagination', 'MutableAuthority', 'ObservationAuthority', 'ObservationLease', 'ObservationRequest', 'ObservationStarted', 'ObservationToken', 'PageExpiry', 'PageFilter', 'PageScope', 'PageSize', 'RepeatDispatch', 'RestartDispatch', 'StaleCAS', 'SuccessCleanup', 'SuccessExit', 'SuccessTruncated', 'TerminalRewrite'}
REQUIRED_SOURCE_SCOPES['SSMDurableCommands'] = {'internal/aws/ssm_commands.go', 'internal/aws/ssm_commands_list.go', 'internal/workload/guestcommand/durable.go'}

BASE_MODELS.add('SNSQueueFanout')
BASE_INVARIANTS['SNSQueueFanout'] = {'Authorized', 'TypeOK', 'ParentPresent', 'BytesBounded', 'DurableAck', 'AuditExact', 'RecipientsExact', 'DestinationsExist', 'CountBounded', 'RefusalUnchanged'}
REQUIRED_MUTANTS['SNSQueueFanout'] = {'SkipQueueParent', 'SkipPayloadBytes', 'DropAuditRow', 'SkipTopicParent', 'SkipQueueAuthorization', 'DropQueueDelivery', 'SkipMessageCount', 'PartialDeliveryOnFailure', 'IgnoreCommitFailure'}
REQUIRED_SOURCE_SCOPES['SNSQueueFanout'] = {'internal/server/server.go', 'internal/aws/sqs_store.go', 'internal/server/sns_test.go', 'internal/aws/sns_store.go', 'internal/aws/sns_sqs_fanout_test.go', 'internal/aws/sns.go', 'internal/aws/sns_sqs_fanout.go'}

BASE_MODELS.add('SSMDocumentState')
BASE_INVARIANTS['SSMDocumentState'] = {'AddressIsolation', 'DeleteCleanup', 'CreateOnlyAbsent', 'HistoryImmutable', 'LatestPrecondition', 'TypeOK', 'DefaultPreserved', 'DeniedPreserves', 'RefusalPreserves'}
REQUIRED_MUTANTS['SSMDocumentState'] = {'SkipLatestVersion', 'IgnoreExplicitDeny', 'SkipGlobalCount', 'KeepDeletedVersions', 'ReplaceHistory'}
REQUIRED_SOURCE_SCOPES['SSMDocumentState'] = {'internal/server/server.go', 'internal/aws/s3.go', 'internal/aws/ssm.go', 'internal/aws/ssm_documents_validation.go', 'internal/aws/ssm_documents.go', 'internal/aws/ssm_documents_api.go'}

# Normalized read-only SSM document version pages.
BASE_MODELS.add('SSMDocumentVersionPage')
BASE_INVARIANTS['SSMDocumentVersionPage'] = set(['TypeOK', 'DeniedHasNoHistory', 'MissingHasNoHistory', 'ContinuationScope', 'AdmittedHasPage', 'MetadataOnly', 'NumericWindow', 'ContinuationEnd'])
REQUIRED_MUTANTS['SSMDocumentVersionPage'] = set(['IgnorePermission', 'IgnoreMissingDefinition', 'IgnoreCursorAddress', 'IgnoreCursorSubject', 'IgnoreCursorStamp', 'IgnoreCursorSize', 'IgnoreCursorPosition', 'IncludeDefinitionBody', 'WindowStartsAtOne', 'ContinuePastEnd'])
REQUIRED_SOURCE_SCOPES['SSMDocumentVersionPage'] = set(['internal/aws/ssm_document_versions.go', 'internal/aws/ssm_documents_api.go'])

BASE_MODELS.add('SecretMetadataUpdate')
BASE_INVARIANTS['SecretMetadataUpdate'] = {'ValidPresent', 'Authorized', 'VersionPreserved', 'StagePreserved', 'ValuePreserved', 'NoPartialVisibility', 'TypeOK', 'ExactMetadata', 'IdentityPreserved', 'PeerPreserved', 'RefusalUnchanged', 'CreatedPreserved', 'DurableAcknowledgement'}
REQUIRED_MUTANTS['SecretMetadataUpdate'] = {'FailedRollback', 'CorruptStagePreserved', 'SkipCommitAcknowledgement', 'SkipValidity', 'SkipExistence', 'SkipFinalStateCheck', 'CorruptIdentityPreserved', 'CorruptVersionPreserved', 'ExposeTentativeWrite', 'CorruptValuePreserved', 'SkipAuthorization', 'WrongDescription', 'CorruptPeerPreserved', 'CorruptCreatedPreserved'}
REQUIRED_SOURCE_SCOPES['SecretMetadataUpdate'] = {'internal/aws/secret_http.go', 'internal/aws/secret_metadata_update.go'}

BASE_MODELS.add('SecretDescriptionWorkflow')
BASE_INVARIANTS['SecretDescriptionWorkflow'] = {'MetadataIdentity', 'ReadRetriesStayReadOnly', 'AcknowledgmentIdentity', 'TypeOK', 'NoStaleFollowupRead', 'LiveWorkKeepsLatch', 'NoValueRetrieval', 'NoWriteWhileUncertain', 'FreshEmissions', 'AcknowledgedStatusPreserved', 'OnePendingSubmission', 'ServerCommitPreserved', 'UnmountHidesDisplay', 'UncertaintyFence'}
REQUIRED_MUTANTS['SecretDescriptionWorkflow'] = {'AbortRollsBackServerCommit', 'PublishStaleRead', 'FailedReconciliationClearsFence', 'StaleACKStartsRefresh', 'RetrieveValueOnRefresh', 'ReadRetryResubmitsMutation', 'AcceptMalformedACK', 'StaleWriteUnlocksNewRequest', 'PublishStaleWrite', 'SkipSynchronousLatch', 'SkipEpochCheck', 'AcceptMalformedMetadata', 'AbortSuppressesServerCommit', 'ACKRefreshResubmitsMutation', 'UnmountKeepsDisplay', 'FailedRefreshLosesACK', 'StaleReadUnlocksNewRequest', 'SkipUncertaintyFence'}
REQUIRED_SOURCE_SCOPES['SecretDescriptionWorkflow'] = {'tools/console/src/secret_description.jsx'}

# Independent bounded native SSM batch transaction contract.
BASE_MODELS.add('SSMBatchDeletion')
BASE_INVARIANTS['SSMBatchDeletion'] = {'TypeOK', 'AdmissionBeforeMutation', 'PendingInvisible', 'NoEarlyResponse', 'FailureAtomic', 'DurableAck', 'PeerFrame', 'ExactDeletion', 'SuccessfulResultsExact', 'MissingIsNotFailure', 'CanceledPreservesState'}
REQUIRED_MUTANTS['SSMBatchDeletion'] = {'CountAfterDedup', 'AllowEmpty', 'IgnoreShape', 'ValidateFirstOnly', 'IgnoreExplicitDeny', 'AuthorizePresentOnly', 'AuthorizeFirstOnly', 'WriteBeforeCommit', 'RespondBeforeCommit', 'PersistFailedCommit', 'AcknowledgeFailedCommit', 'PersistCanceledWork', 'PersistStorageFailure', 'DeleteForeignRegion', 'DeleteUnrelatedName', 'RetainTarget', 'MutatePeerValue', 'KeepDuplicates', 'ReverseResults', 'ReportMissingAsDeleted', 'HideMissingResults', 'RejectMissing', 'MutatePeerVersion'}
REQUIRED_SOURCE_SCOPES['SSMBatchDeletion'] = {'internal/aws/parameters.go', 'internal/aws/ssm.go'}

BASE_MODELS.add('SQSBatchDeletion')
BASE_INVARIANTS['SQSBatchDeletion'] = {'DurableAck', 'ParentBeforeMutation', 'PeerFrame', 'NoEarlyResponse', 'PurgeBeforeResolution', 'PreflightBeforeEffects', 'IAMBinding', 'CommittedStateExact', 'TypeOK', 'FailureAtomic', 'VerifiedBeforeCommit', 'OrderedPartition', 'BothArraysPresent', 'SemanticFailuresCommit', 'AuthorizationBeforeTransaction', 'PendingInvisible', 'ResolutionExact', 'SanitizedFailure', 'DeleteAcknowledged'}
REQUIRED_MUTANTS['SQSBatchDeletion'] = {'ReuseSelectedReceipt', 'LeakInternalFailure', 'IgnoreDeny', 'ReplyBeforeCommit', 'AcceptRetiredQueueReceipt', 'ReverseFailed', 'ReverseSuccessful', 'OmitSuccessfulArray', 'SkipShape', 'SkipFinalQueueCheck', 'SkipQueueURL', 'PurgePeerRows', 'SkipExpiryCleanup', 'UseBatchIAMAction', 'IgnorePersistedDuplicate', 'AcknowledgeUncommittedDeletion', 'DropResolvedFailure', 'ValidateFirstIDOnly', 'WrongSenderFault', 'IgnorePurgeFailure', 'ResolvePeerReceipts', 'DropResolvedSuccess', 'RejectAllInvalidHandles', 'SkipMaximumCount', 'OmitFailedArray', 'AcceptPreviousReceipt', 'DiscardCommittedExpiry', 'IgnoreCommitFailure', 'SkipMinimumCount', 'SkipFinalIDCheck', 'SkipQueueRecheck', 'SkipFinalReceiptCheck', 'PublishFailedTransaction', 'AuthorizePeerQueue', 'IgnoreAffectedCount', 'ExposeStagedCleanup', 'ValidateFirstReceiptOnly', 'SkipFinalExpiryCheck', 'SkipDistinctIDs'}
REQUIRED_SOURCE_SCOPES['SQSBatchDeletion'] = {'internal/aws/sqs_store.go', 'internal/aws/sqs_batch_delete.go', 'internal/aws/sqs.go'}


# Bounded, reachable-seed NIC bookkeeping model; not physical packet authority.
BASE_MODELS.add('NICSessionBookkeeping')
BASE_INVARIANTS['NICSessionBookkeeping'] = {'TupleTombstones', 'RevocationRetainsDebt', 'IncomingIsolation', 'ClosedQueuesEmpty', 'ImmutableTuples', 'EffectNotCleanupProof', 'LiveAccounting', 'RewrapPreservesState', 'ChargedAttempts', 'TupleDirectionGuard', 'BudgetMonotone', 'NoClosedAdmission', 'LateSuccessRejected', 'DrainRequiresJoins', 'SingleDelivery', 'TypeOK'}
REQUIRED_SOURCE_SCOPES['NICSessionBookkeeping'] = {'internal/workload/guestnet/tcp_sessions.go'}
REQUIRED_MUTANTS['NICSessionBookkeeping'] = {'DeliverStaleServiceFrame', 'AdmitSecondDelivery', 'ReadAdmittedAfterClose', 'ErasePossibleEffect', 'ReleaseWithPendingCallback', 'RewrapDropsPendingQueue', 'KeepRevokedQueue', 'ReuseBeforeQuarantine', 'ReuseLiveTuple', 'PublishLateWriteSuccess', 'CrossSessionQueue', 'SkipByteCharge', 'ReleaseWithoutWatcher', 'NICDrainWithoutChildren', 'ReuseFirstTuple', 'ReleaseWithPendingRead', 'ResetIncarnationBudget', 'AcceptWrongIncomingTuple', 'SkipFrameCharge', 'MutateAllocatedService', 'ReleaseLiveOnRevoke', 'RevokeErasesReadDebt'}


# Reachable-seed operation protocol abstraction, not transport or implementation proof.
BASE_MODELS.add('ProbeOperationLifecycle')
BASE_INVARIANTS['ProbeOperationLifecycle'] = {'EvictedForgotten', 'RouteRetained', 'PoisonSticky', 'WireUnknown', 'TypeOK', 'NoLateHostAcceptance', 'AtMostOnce', 'WireResult', 'WorkerBound', 'PoisonExclusion', 'SettlementEvidence', 'ScopedIdentity', 'ScopeImmutable', 'ResultSticky', 'ValidatedAdmission', 'RouteBeforeDispatch', 'LookupIsolation', 'ImmutableBinding', 'WireSettlement', 'DuplicateIsolation', 'TimelySuccess', 'WireRoute', 'RetainedExact', 'WireIdentity', 'RetainedBound', 'WorkerDebt'}
REQUIRED_SOURCE_SCOPES['ProbeOperationLifecycle'] = {'docs/private-http-probe-operations.md', 'internal/workload/guesttcp/http_probe_scope.go', 'internal/workload/guesttcp/http_probe_operation.go', 'internal/workload/guesttcp/http_probe_scope_test.go', 'internal/workload/guesttcp/http_probe_observation_test.go', 'internal/workload/guesttcp/http_probe_wire_test.go', 'internal/workload/guesttcp/http_probe_wire.go', 'internal/workload/guesttcp/http_probe_operation_test.go', 'internal/workload/guesttcp/http_probe_context_test.go', 'internal/workload/guesttcp/http_probe_observation.go'}
REQUIRED_MUTANTS['ProbeOperationLifecycle'] = {'EvictBeforeRetention', 'EvictRunningHandle', 'EvictRawHandle', 'ReplayForgottenKey', 'AcceptAfterHostDeadline', 'WireReadyMeansSettled', 'OverwriteReadyResult', 'EvictSettledHandle', 'UnknownMeansSettled', 'WireDropsAllocatedRoute', 'WireRehabilitatesFailure', 'RenewDuplicateDeadline', 'RetainInvalidContext', 'RepeatDuplicateDispatch', 'ScorePoisonedResult', 'AdmitZeroKey', 'WireWrongIdentity', 'IgnoreLookupOwnership', 'ForgetFailedRoute', 'DispatchBeforeRoute', 'AdoptForeignDuplicate', 'OmitWorkerBudget', 'PublishLateSuccess', 'ReleaseTimeoutWorker', 'ClearPoisonOnValidRead', 'SettleRunningWorker', 'OmitHandleBudget', 'UnsealedScopedStart', 'RebindScope'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('TCPRouteClassification')
BASE_INVARIANTS['TCPRouteClassification'] = {'CompleteSelection', 'ExactDirectionalTuple', 'CopiedConfiguration', 'ConstructorGuard', 'NonzeroPorts', 'SoleIndex', 'FailClosed', 'TypeOK', 'NoAmbiguousRoutes'}
REQUIRED_MUTANTS['TCPRouteClassification'] = {'SkipSyntax', 'DiscardCopiedRouteList', 'AcceptOverlappingConstructor', 'Ignore_lip', 'AlwaysFirstIndex', 'SkipDirection', 'ZeroPeerPort', 'IgnoreFixedPeerPort', 'LoseWildcard', 'Ignore_pip', 'ReverseDirection', 'Ignore_pm', 'Ignore_lm', 'Ignore_lp'}
REQUIRED_SOURCE_SCOPES['TCPRouteClassification'] = {'internal/workload/guestnet/tcp_routes.go'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('FrameCodecLifecycle')
BASE_INVARIANTS['FrameCodecLifecycle'] = {'EncoderNoRetry', 'OneWrite', 'EncoderSuccess', 'EncoderSerialization', 'TypeOK', 'DecoderPoison', 'UncertainSticky', 'DecoderSerialization', 'HeaderBeforeBody', 'LocalRejectNoIO', 'NoBodyForInvalidHeader', 'BoundedReads', 'DecoderNoRetry', 'DecoderSuccess', 'EncoderPoison'}
REQUIRED_MUTANTS['FrameCodecLifecycle'] = {'DecoderForgetsPoison', 'EncoderRetriesPoison', 'InvalidLocalPoison', 'EncoderForgetsPoison', 'FalseWriteSuccess', 'PartialBodySuccess', 'DecoderRetriesPoison', 'IgnoreWriteError', 'ConcurrentDecoderStart', 'ConcurrentEncoderStart', 'InvalidLocalWrites', 'ForgetPartialEffect', 'IgnorePartialHeader', 'IgnoreShortWrite', 'IgnoreInvalidLength', 'HeaderFailureEntersBody', 'DuplicateHeaderRead', 'DuplicateWrite'}
REQUIRED_SOURCE_SCOPES['FrameCodecLifecycle'] = {'internal/workload/guestnet/frame.go'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('PersistentTransportLifecycle')
BASE_INVARIANTS['PersistentTransportLifecycle'] = {'SelectedDebt', 'CompletionJoin', 'ProbePumpDebt', 'QueueSealed', 'NoLateSuccess', 'CapacityRelease', 'ChildJoin', 'TypeOK', 'NoInvalidAdmission', 'ReadJoin', 'QueueOwnership', 'EffectRetained'}
REQUIRED_MUTANTS['PersistentTransportLifecycle'] = {'ReleaseUncertainResources', 'ForgetPendingSend', 'ExitWithSelectedDebt', 'EnqueueAfterSendJoined', 'EnqueueAfterClosure', 'ForgetPendingDial', 'FinishBeforeWriter', 'PublishLateWriteSuccess', 'ExitWithoutQueueSeal', 'EraseUncertainWriteEffect', 'SelectAfterProbeClose', 'FinishBeforeOwnedClose', 'LoseQueuedAcknowledgement', 'ForgetPendingRead', 'AdmitAfterRevocation'}
REQUIRED_SOURCE_SCOPES['PersistentTransportLifecycle'] = {'internal/workload/guesttcp/transport_persistent_test.go', 'internal/workload/guesttcp/transport_persistent.go', 'internal/workload/guesttcp/transport.go'}


# Bounded classification model for dropping unowned persistent-NIC guest frames.
BASE_MODELS.add('PersistentIngressPolicy')
BASE_INVARIANTS['PersistentIngressPolicy'] = {'AcceptOnlyOwnedValid', 'TypeOK', 'OwnedProbeAbuseRevokes', 'DroppedNotChargedOrAccepted', 'OwnedNeverDropped', 'UnownedNeverRevokes'}
REQUIRED_MUTANTS['PersistentIngressPolicy'] = {'HandleUntrustedARP', 'ChargeDropped', 'RevokeUnhandled', 'DropOwnedProbe', 'SkipTCPParse', 'AcceptSpoofedProbe'}
REQUIRED_SOURCE_SCOPES['PersistentIngressPolicy'] = {'internal/workload/guesttcp/transport_persistent_test.go', 'internal/workload/guesttcp/transport_persistent.go', 'internal/workload/guesttcp/transport.go'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('PacketAdmission')
BASE_INVARIANTS['PacketAdmission'] = {'HeaderSound', 'BoundedCursor', 'OptionComplete', 'Progress', 'OptionSound'}
REQUIRED_MUTANTS['PacketAdmission'] = {'SkipTTL', 'AllowUnknown', 'SkipTCPHeaderMin', 'IgnoreEOLTail', 'RejectMSS', 'SACKPermWrongLength', 'LargeScale', 'SACKInvalidBlockWidth', 'SkipTCPChecksum', 'AllowDuplicate', 'AllowTruncatedTimestamp', 'SkipVersionIHL', 'SACKTooShort', 'SkipProtocol', 'RejectNOP', 'MSSWrongLength', 'SkipTotalMax', 'MSSWithoutSYN', 'ScaleWithoutSYN', 'SkipFragment', 'SACKPermWithoutSYN', 'TimestampWrongLength', 'SACKWithoutACK', 'SkipTCPHeaderMax', 'SkipDestinationPort', 'RejectAllOptions', 'SkipEtherType', 'SACKWithSYN', 'ZeroMSS', 'SkipReserved', 'SkipFrameMax', 'SkipSourcePort', 'SkipIPChecksum'}
REQUIRED_SOURCE_SCOPES['PacketAdmission'] = {'internal/workload/guestnet/packet.go'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('EngineLifecycle')
BASE_INVARIANTS['EngineLifecycle'] = {'ReleaseAfterDestroy', 'WorkerBound', 'NoTimerAfterReset', 'RegistrationBeforeDone', 'CloseWaitsMutation', 'ConnectionJoin', 'ConnectionOwnership', 'TimerJoin', 'NoInvalidAdmission', 'DialJoin', 'SingleDial', 'RejectedRollback', 'EndpointJoin', 'LateConnectionJoin', 'WorkerReservation', 'DeadlineBound', 'TypeOK', 'CaptureRetained', 'WorkerDebt'}
REQUIRED_MUTANTS['EngineLifecycle'] = {'ReadmitDial', 'DestroyBeforeDialDone', 'ExceedWorkerBudget', 'ReleaseSlotEarly', 'LeakRejectedSlot', 'ReleaseWorkersEarly', 'CloseBeforeTimerReset', 'RetainDeadlineTimer', 'DialAfterCancellation', 'ForgetRegistration', 'CloseOverDeadlineMutation', 'RepeatCloseCapture', 'ExtendAbsoluteLifetime', 'MutationAfterCancellation', 'DoneBeforeEndpointReturn', 'MutationAfterAbsoluteExpiry', 'ForgetLateConnectionClose', 'DestroyBeforeConnectionClosed', 'ForgetConnectionPointer', 'LoseReservedSlot'}
REQUIRED_SOURCE_SCOPES['EngineLifecycle'] = {'internal/workload/guesttcp/engine.go', 'go.mod', 'go.sum'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('ARPTrustedReply')
BASE_INVARIANTS['ARPTrustedReply'] = {'AdmissionSound', 'ConstructorExact', 'TrustedReply', 'ReplyFormat', 'AdmissionComplete', 'ImmutableBinding'}
REQUIRED_MUTANTS['ARPTrustedReply'] = {'WrongReplyTargetMAC', 'WrongReplyLength', 'WrongReplySenderIP', 'SkipEtherSource', 'WrongReplySenderMAC', 'SkipEtherType', 'SkipDestination', 'RejectBroadcast', 'SkipHardwareLength', 'WrongReplySource', 'WrongReplyPadding', 'SkipTargetIP', 'WrongReplyOpcode', 'AcceptBadBinding', 'SkipMinimumLength', 'SkipProtocolLength', 'SkipMaximumLength', 'WrongReplyTargetIP', 'SkipSenderIP', 'WrongReplyDestination', 'SkipProtocol', 'SkipOpcode', 'SkipPadding', 'RetainCallerAlias', 'SkipHardware', 'RejectDirectedRefresh', 'SkipTargetMAC', 'SkipSenderMAC'}
REQUIRED_SOURCE_SCOPES['ARPTrustedReply'] = {'internal/workload/guestnet/arp.go'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('PassiveServiceBoundary')
BASE_INVARIANTS['PassiveServiceBoundary'] = {'NoOwnershipTransfer', 'PreserveFailure', 'DeadlineExact', 'OutputExact', 'ErrorPrecedence', 'ReceiveExact', 'ExpiryExact', 'ConstructorExact', 'AccountRejected', 'DelegationExact'}
REQUIRED_MUTANTS['PassiveServiceBoundary'] = {'WrongServiceReceive', 'IgnoreElapsedParent', 'WrongReceiveEngine', 'EraseWrappedFailure', 'ClampBeforeWindowValidation', 'IgnoreOutputBudget', 'AcceptExpiredRequest', 'BypassPersistentQueue', 'SkipRouteValidation', 'IgnoreParentCancellation', 'IgnoreParentPresence', 'SkipMixedBinding', 'AllowOverlappingRoute', 'PrematureOwnership', 'IgnoreServiceRevocation', 'MissingService', 'IgnoreEarlierParent', 'RequireSameLocalIP', 'IgnoreContextCause', 'UnaccountedOutput', 'CrossRouteOutput'}
REQUIRED_SOURCE_SCOPES['PassiveServiceBoundary'] = {'internal/workload/guesttcp/passive_lifetime.go', 'internal/workload/guesttcp/transport_service.go', 'internal/workload/guesttcp/transport_passive.go'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('HTTPObservationLifecycle')
BASE_INVARIANTS['HTTPObservationLifecycle'] = {'RawAccounting', 'DeadlineImmutable', 'NoBodyConsumption', 'ReceivedAtObserved', 'CleanupRequested', 'InformationalBound', 'NoPostTimeoutPublication', 'RetainedWorkerDebt', 'PublicationEvidence', 'StatusPreserved', 'RawHeaderBound', 'InfoAccounting', 'TypeOK', 'RequestBound', 'TimeoutRequestsClose'}
REQUIRED_MUTANTS['HTTPObservationLifecycle'] = {'TimeoutOmitsClose', 'ResetInformationalHistory', 'AcceptBareOrFoldedLines', 'IgnoreCumulativeFields', 'ConsumeResponseBody', 'AcceptOutOfRangeStatus', 'IgnoreRawByteLimit', 'AcceptUnsupportedVersion', 'ForgeHeaderTimestamp', 'AcceptSwitchingProtocols', 'AcceptOwnerFailure', 'AcceptUnsupportedMinor', 'IgnoreInformationalLimit', 'ResetSharedByteBudget', 'ResetCumulativeFieldCount', 'AcceptArbitraryPath', 'ReleaseOnCallerTimeout', 'IgnoreFinalDeadline', 'PublishUncertainCleanup', 'FailureOmitsCleanup', 'RetryShortWrite', 'AcceptJoinedCancellationError', 'PromoteErrorStatus', 'LateWorkerPublishes', 'RenewOriginalDeadline'}
REQUIRED_SOURCE_SCOPES['HTTPObservationLifecycle'] = {'internal/workload/guesttcp/http_observation.go'}


# Bounded source-correspondence model; explicit limits remain in registry.
BASE_MODELS.add('ListenerLifecycle')
BASE_INVARIANTS['ListenerLifecycle'] = {'AttemptRetention', 'SessionBound', 'OwnerRetention', 'OnePendingAccept', 'BudgetAccounting', 'NoLateAdmission', 'OneAcceptAdmission', 'JoinBeforeDestroy', 'CapacityAfterJoin', 'SharedCapacity', 'NoEarlyRelease', 'BoundedDeadline', 'TimerResetAttempted', 'SequenceRetention'}
REQUIRED_MUTANTS['ListenerLifecycle'] = {'ParallelAccept', 'LateAcceptStart', 'LateAcceptPublish', 'AcceptUnrecordedPort', 'AcceptReleasedPort', 'AcceptSecondConnection', 'ForgetAttempt', 'ForgetOwnedWrapper', 'SkipAggregateFrameCharge', 'SkipAggregateByteCharge', 'IgnoreFrameBudget', 'AcceptBadSYNFlags', 'AcceptSYNPayload', 'AcceptBadTuple', 'AllowChangedSYN', 'AllowSealedSYN', 'ReuseHeldPort', 'IgnoreOpenConnection', 'IgnoreSessionBound', 'UnrecordedData', 'DestroyWithAcceptDebt', 'DestroyWithConnectionDebt', 'DestroyBeforeShutdown', 'IgnoreRegisteredAcceptJoin', 'IgnoreUnownedCloseJoin', 'ClosedFlagIsNotReturn', 'ReleaseBeforeDestroy', 'EraseExternalWorkers', 'SkipCleanupTimer', 'SkipConnectionTimer', 'UnclampedDeadline', 'KeepWrapperOnCloseError', 'ForgetWrapperBeforeClose', 'ForgetPortOnConnectionClose', 'ResetBudgetOnClose', 'RewriteFirstSequence'}
REQUIRED_SOURCE_SCOPES['ListenerLifecycle'] = {'internal/workload/guesttcp/listener.go', 'go.mod', 'go.sum'}


# Bounded selected-capability command forwarding, not physical authority.
BASE_MODELS.add('CommandDispatchLifecycle')
BASE_INVARIANTS['CommandDispatchLifecycle'] = {'Admission', 'ExactDomain', 'ReadOnly', 'UnknownNotSettled', 'AtMostOnce', 'TypeOK', 'ReadAfterExpiry', 'ReadAdmission', 'OriginalDeadline', 'DuplicatePreserved'}
REQUIRED_MUTANTS['CommandDispatchLifecycle'] = {'RepeatDuplicateExecution', 'IgnoreService', 'RenewFromReceipt', 'UnknownMeansSettled', 'ReadIgnoresShape', 'IgnoreDomain', 'IgnoreShape', 'ReadIgnoresBinding', 'FreshCheckBeforeDuplicate', 'StartRefusalMeansSettled', 'ReadEntersStart', 'ReadIgnoresService', 'IgnoreExpiry', 'ReadRequiresLiveClock', 'IgnoreQualification', 'IgnoreBinding'}
REQUIRED_SOURCE_SCOPES['CommandDispatchLifecycle'] = {'internal/workload/guesttcp/http_probe_command.go'}

# Exact bounded owned-session composition obligations, additive to accepted models.
BASE_MODELS.add('OwnedProbeSessionLifecycle')
BASE_INVARIANTS['OwnedProbeSessionLifecycle'] = {'NoUnsafeException', 'ImmutableBinding', 'FailedPacketNotPublished', 'NoTokenReplay', 'NoNeedlessSeal', 'NoInvalidPublication', 'CloseBeforeJoin', 'OneApply', 'TentativeHidden', 'TerminalSeal', 'CloseOnce', 'EvidenceHasSuccess', 'NoInvalidAdmission', 'TypeOK', 'DebtUntilDrain'}
REQUIRED_MUTANTS['OwnedProbeSessionLifecycle'] = {'ReleaseBeforeGateDrain', 'ObservationException', 'IgnoreOwnerSeal', 'SealWithoutClose', 'IOAfterSeal', 'FailedInjectionCreatesProof', 'AdmitAfterSeal', 'DuplicateApply', 'PublishFailedApply', 'PublishAfterRevoke', 'DiscardCompletedInboundException', 'IgnoreClaimedToken', 'RebindOnRevoke', 'IgnoreOriginalCancellation', 'ReleaseBeforeIODrain', 'RepeatClose', 'AcceptSwallowedCallback', 'ReuseSuccessfulContext', 'ResetTokenAfterSuccessfulCall', 'ExposeFailedTentative', 'IgnoreMixedTransportFailure', 'AcceptForeignMarker', 'AcceptIndependentProviderError', 'AcceptProviderWrap', 'ReadTentative', 'PublishProviderError', 'JoinBeforeCloseReturn', 'ReleaseCloseError', 'OutboundException'}
REQUIRED_SOURCE_SCOPES['OwnedProbeSessionLifecycle'] = {'internal/workload/guesttcp/local_injection_outcome.go', 'internal/workload/guesttcp/owned_probe_session.go', 'internal/workload/guesttcp/transport.go', 'internal/workload/guesttcp/transport_persistent.go'}
BASE_MODELS.add('OwnedProbeAttachmentLifecycle')
BASE_INVARIANTS['OwnedProbeAttachmentLifecycle'] = {'TypeOK', 'OwnerDebt', 'TransferredOnlySuccess', 'TransportDebt', 'NoInvalidAdmission', 'IndependentJoins', 'AdmissionOnlyContext', 'RetainedFailureHandle', 'PublishedOnlyBound', 'SingleAttach', 'NoLatePublish', 'ReturnedTransferExact', 'ImmutableDescriptor'}
REQUIRED_MUTANTS['OwnedProbeAttachmentLifecycle'] = {'ForgetTransferredService', 'ReleaseFailedOwner', 'DropFailureHandle', 'PublishFailedBinding', 'IgnoreExpiredAdmission', 'InferOwnerFromTransport', 'ReleaseFailedTransport', 'UseCallerLifetime', 'IgnoreRevokedAdmission', 'RebindAtConstruction', 'PublishAfterRevoke', 'PublishAfterCallerExpiry', 'InferTransportFromOwner', 'TransferOnFailedConstruction', 'RepeatConstructor', 'ReuseReservedOwner'}
REQUIRED_SOURCE_SCOPES['OwnedProbeAttachmentLifecycle'] = {'internal/workload/guesttcp/owned_probe_attachment.go'}
BASE_MODELS.add('OwnedProbeDispatchPolicy')
BASE_INVARIANTS['OwnedProbeDispatchPolicy'] = {'DispatchComplete', 'DispatchSound', 'ExactReplyMatch', 'ImmutableCanonical'}
REQUIRED_MUTANTS['OwnedProbeDispatchPolicy'] = {'CaptureWrongCanonical', 'IgnoreReply_length', 'IgnoreProbe_localIP', 'DropARPEarlyBranch', 'IgnorePassive_peerIP', 'IgnoreReply_hlen', 'IgnoreReply_tip', 'UseMutatedCallerBinding', 'IgnorePassive_localMAC', 'IgnoreReply_eth', 'IgnoreProbe_peerIP', 'IgnoreReply_dst', 'IgnoreReply_smac', 'IgnorePassive_peerMAC', 'IgnorePassive_localPort', 'RemoveReplyDirection', 'IgnoreProbe_localMAC', 'IgnoreTCPDirection', 'IgnoreARPOptIn', 'IgnoreReply_htype', 'IgnoreReply_padding', 'IgnoreProbe_peerPort', 'IgnoreReply_tmac', 'IgnoreProbeLowerPort', 'AllowMalformedTCP', 'IgnorePassiveOptIn', 'IgnoreReply_sip', 'ReverseARPDirection', 'IgnoreResponderPresence', 'IgnoreResponderReady', 'IgnoreProbe_peerMAC', 'IgnoreReply_src', 'IgnoreProbeUpperPort', 'IgnoreReply_op', 'IgnoreReply_plen', 'IgnoreReply_ptype', 'IgnorePassive_localIP'}
REQUIRED_SOURCE_SCOPES['OwnedProbeDispatchPolicy'] = {'internal/workload/guesttcp/owned_probe_session.go', 'internal/workload/guestnet/arp.go'}
OWNED_COMPOSITION_BOUNDS = {'OwnedProbeSessionLifecycle': 'Original one-session/transaction and two facade calls retained, plus finite private-token provenance, three cancellation windows and exact provider propagation. No liveness.', 'OwnedProbeAttachmentLifecycle': 'One preissued owner and immutable descriptor, two attachment attempts, one constructor, independent pending/ok/error owner and transport joins. Exhaustive finite safety abstraction.', 'OwnedProbeDispatchPolicy': 'Canonical reply plus14single-field corruptions, immutable original/caller mutation; explicit normalized probe/passive tuples including source port boundaries; five frame classes, three directions and independent opt-in/presence/readiness booleans.'}
OWNED_COMPOSITION_CONFIG = {'OwnedProbeSessionLifecycle': 'SPECIFICATION Spec\nCHECK_DEADLOCK FALSE\nINVARIANTS TypeOK NoInvalidAdmission NoInvalidPublication TentativeHidden CloseOnce CloseBeforeJoin DebtUntilDrain ImmutableBinding OneApply TerminalSeal EvidenceHasSuccess NoUnsafeException NoTokenReplay FailedPacketNotPublished NoNeedlessSeal\n', 'OwnedProbeAttachmentLifecycle': 'SPECIFICATION Spec\nCHECK_DEADLOCK FALSE\nINVARIANTS TypeOK NoInvalidAdmission SingleAttach TransferredOnlySuccess ReturnedTransferExact PublishedOnlyBound NoLatePublish RetainedFailureHandle IndependentJoins OwnerDebt TransportDebt ImmutableDescriptor AdmissionOnlyContext\n', 'OwnedProbeDispatchPolicy': 'SPECIFICATION Spec\nCHECK_DEADLOCK FALSE\nINVARIANTS ImmutableCanonical ExactReplyMatch DispatchSound DispatchComplete\n'}


# Exact bounded EC2 attachment coordinator guard obligation.
BASE_MODELS.add('EC2GuestAttachmentLifecycle')
BASE_INVARIANTS['EC2GuestAttachmentLifecycle'] = {'RetainedScope', 'RegisteredBeforeIO', 'BackendIndependent', 'AdvanceGuard', 'NoReconstruction', 'DurableBeforeConsumption', 'ImmutableAssociation', 'IndependentDrain', 'TypeOK', 'DurableSealAck', 'PreparationExact', 'SealBeforeAck', 'ProfileGuard', 'PublicationAdmission'}
REQUIRED_MUTANTS['EC2GuestAttachmentLifecycle'] = {'TransportBeforeRegistration', 'PrepareDeletedProfile', 'PublishAfterSeal', 'OrdinaryAdvanceBypass', 'DrainWithoutTransportJoin', 'PublishAfterCancellation', 'DrainWithoutOwnerJoin', 'AdoptUnknownPrepare', 'AcknowledgeUnwrittenSeal', 'ConsumeBeforeJournal', 'SealWithoutOwnerRevoke', 'AdvanceWrongIdentity', 'LocalDrainClaimsBackend', 'TransportAfterSeal', 'DrainDuringConstruction', 'AdvanceBeforeSeal', 'IgnoreAssociation', 'RenewAttachmentDeadline', 'ProfileGuardRemoved', 'PrepareAfterLeaseAdvance', 'RestartRestoresReceipt', 'PublishUnknownCommit'}
REQUIRED_SOURCE_SCOPES['EC2GuestAttachmentLifecycle'] = {'internal/aws/ec2_guest_lease.go', 'internal/aws/ec2_guest_attachment.go', 'internal/aws/iam_instance_profiles.go'}
EC2_ATTACHMENT_BOUNDS = 'One held lease, one retained association/reservation, one owner and transport construction, one seal, one profile mutation, one held-to-contain advance and one restart. Symbolic fixed deadlines and exact identity; all finite schedules from empty journal, no seeds or depth cutoff.'
EC2_ATTACHMENT_CONFIG = 'SPECIFICATION Spec\nCHECK_DEADLOCK FALSE\nINVARIANTS TypeOK PreparationExact DurableBeforeConsumption RegisteredBeforeIO PublicationAdmission SealBeforeAck DurableSealAck BackendIndependent IndependentDrain AdvanceGuard ProfileGuard ImmutableAssociation RetainedScope NoReconstruction\n'

COMMAND_DISPATCH_BOUNDS = 'One selected capability/key, two sequential commands, clock0..3 and original requested deadlines1..4; existing key classes none/exact/foreign, independent lower-layer admission/refusal. Forwarded deadline is not effective scope-capped deadline.'
COMMAND_DISPATCH_CONFIG = 'INIT Init\nNEXT Next\nCHECK_DEADLOCK FALSE\nINVARIANT TypeOK\nINVARIANT Admission\nINVARIANT OriginalDeadline\nINVARIANT ReadOnly\nINVARIANT UnknownNotSettled\nINVARIANT DuplicatePreserved\nINVARIANT ExactDomain\nINVARIANT ReadAfterExpiry\nINVARIANT AtMostOnce\nINVARIANT ReadAdmission\n'


# Independent bounded Auto Scaling plan capacity-target contract.
BASE_MODELS.add('ApplicationScalingScheduleRecovery')
BASE_INVARIANTS['ApplicationScalingScheduleRecovery'] = {
    'TypeOK',
    'ObservedTimeOnly',
    'DueNameOrder',
    'ReceiptAndAck',
    'FailedBoundsKeepCapacity',
    'SuccessChangesCapacity',
    'PriorWorkDurable',
    'NextTargetAfterFault',
    'PolicyAfterDrain',
    'PeerFrame',
}
REQUIRED_MUTANTS['ApplicationScalingScheduleRecovery'] = {
    'AckOnClock',
    'SelectNewestDue',
    'ExecuteFutureDue',
    'ReprocessAcknowledged',
    'DiscardActionReceipt',
    'DiscardActionAck',
    'LosePriorEntries',
    'AcknowledgeIncompatibleAsSuccess',
    'ClampToConflictingUpper',
    'SkipSuccessfulCapacity',
    'UndoEarlierOnFault',
    'CrashForgetsReceipt',
    'TransientFailureStopsOtherTarget',
    'EvaluateBeforeAction',
    'SkipMinuteCheckpoint',
    'WritePeerDuringMainAction',
    'SkipPeerNativeWrite',
}
REQUIRED_SOURCE_SCOPES['ApplicationScalingScheduleRecovery'] = {
    'internal/aws/application_scaling_schedule.go',
    'internal/aws/application_scaling_store.go',
    'internal/aws/application_scaling_worker.go',
}

BASE_MODELS.add('ApplicationScalingWorker')
BASE_INVARIANTS['ApplicationScalingWorker'] = {
    'TypeOK',
    'Authority',
    'ExclusiveOwner',
    'ClockDoesNotExecute',
    'ReadKeepsWork',
    'RestartKeepsWork',
    'RefusalPreservesStore',
    'ExpiredScheduleRecorded',
    'ExactWorkerTarget',
    'OnlyWorkerAtDue',
    'SelectedWorkIsDue',
    'PendingOnly',
    'ScheduledPublication',
    'MetricPublication',
    'ActivityMatches',
    'PeerAndDimension',
    'DeregisterKeepsTable',
}
REQUIRED_MUTANTS['ApplicationScalingWorker'] = {
    'IgnoreScalingGrant',
    'IgnoreTableGrant',
    'AcquirePlanDimension',
    'PlanTakesAppDimension',
    'MarkDoneAtDue',
    'DescribeExecutesPending',
    'RestartLosesSchedule',
    'PublishCanceledWork',
    'PublishFailedTransaction',
    'OmitFailureReceipt',
    'RetryTerminalGeneration',
    'ResizeExpiredGeneration',
    'IgnoreTargetUID',
    'AdoptRecreatedTable',
    'SelectFutureAction',
    'SelectConsumedSchedule',
    'ReplayCommittedMinute',
    'LoseCapacityOnSchedule',
    'OmitScheduledBounds',
    'OmitExecutionMarker',
    'LoseEvaluatedMinute',
    'AcceptOneHigh',
    'AcceptFourteenLow',
    'JoinForeignSeries',
    'AdmitOpenBucket',
    'BridgeMissingMinute',
    'BypassScaleOutCooldown',
    'BypassScaleInCooldown',
    'BypassScaleInSuppression',
    'OmitActivity',
    'PublishPeerCapacity',
    'OverwriteOtherDimension',
    'DeleteChangesNativeCapacity',
}
REQUIRED_SOURCE_SCOPES['ApplicationScalingWorker'] = {
    'internal/aws/application_scaling_api.go',
    'internal/aws/application_scaling_list.go',
    'internal/aws/application_scaling_schedule.go',
    'internal/aws/application_scaling_store.go',
    'internal/aws/application_scaling_worker.go',
    'internal/aws/autoscalingplans_store.go',
    'internal/aws/catalog/application_scaling.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/application-autoscaling.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/application-autoscaling.jsx',
    'tools/console/src/application-autoscaling.mjs',
    'tools/console/src/catalog.jsx',
}

BASE_MODELS.add('AutoScalingPlanTargets')
BASE_INVARIANTS['AutoScalingPlanTargets'] = {'TypeOK', 'BoundedWhileOwned', 'OnlyAuthorizedValid', 'NoOwnershipSteal', 'DeleteKeepsCapacity', 'RejectionFrame', 'OtherTeamUnchanged', 'PendingInvisible'}
REQUIRED_MUTANTS['AutoScalingPlanTargets'] = {'OmitAuthorization', 'OmitValidation', 'SkipCapacityBound', 'ClampLowerOnly', 'StealOwnership', 'RevertOnDelete', 'WriteOtherTeam', 'ExposePendingState', 'ReuseTableGeneration', 'RejectWritesCapacity', 'RejectClaimsOwner'}
REQUIRED_SOURCE_SCOPES['AutoScalingPlanTargets'] = {'internal/aws/autoscalingplans_store.go', 'internal/aws/autoscalingplans_http.go', 'internal/aws/autoscalingplans_dispatch.go', 'internal/aws/s3.go', 'internal/aws/ssm.go', 'internal/server/server.go'}

# Console request ownership is independent of the native transaction model.
BASE_MODELS.add('ScalingPlanConsole')
BASE_INVARIANTS['ScalingPlanConsole'] = {
    'TypeOK', 'OnlyCurrentReplyPublishes', 'SuccessRequiresAck', 'RetryRequiresNamedRefresh',
}
REQUIRED_MUTANTS['ScalingPlanConsole'] = {
    'PublishRetiredRead', 'UnknownAsAcknowledged', 'ResendUncertainWrite', 'ListUnlocksWrite',
}
REQUIRED_SOURCE_SCOPES['ScalingPlanConsole'] = {
    'internal/server/server.go', 'internal/server/web/app.js',
    'tools/console/src/autoscaling-plans.jsx', 'tools/console/src/autoscaling-plans.mjs',
    'tools/console/src/console-navigation.mjs', 'tools/console/src/main.jsx',
}

# Independent EC2 read-only discovery admission contract. These fixed sets must
# not be derived from the mutable registry, which this gate validates.
BASE_MODELS.add('EC2SecurityGroupConsoleEpoch')
BASE_INVARIANTS['EC2SecurityGroupConsoleEpoch'] = {'TypeOK', 'EligibleRequest', 'ReadOnlyOperation', 'OnlyCurrentScope', 'OnlySelectedVPC', 'FailuresNeverEmpty'}
REQUIRED_MUTANTS['EC2SecurityGroupConsoleEpoch'] = {'UnsignedRequest', 'UnadvertisedRequest', 'HandoffRequest', 'NativeVPCRequest', 'WrongOperation', 'LateReply', 'OldRowsPersist', 'WrongVPC', 'RefusalAsEmpty'}
REQUIRED_SOURCE_SCOPES['EC2SecurityGroupConsoleEpoch'] = {'internal/server/server.go', 'internal/server/web/app.js', 'tools/console/src/ec2-readonly.jsx', 'tools/console/src/ec2-response.mjs', 'tools/console/src/ec2-security-groups.mjs', 'tools/console/src/ec2-vpc-security-groups.jsx', 'tools/console/src/main.jsx'}
# These models were already registered on main. Pin their reviewed inventory
# explicitly so deleting a pre-existing property, scope or control cannot evade the gate.
BASE_MODELS.add('SimpleDBConsoleEpoch')
BASE_INVARIANTS['SimpleDBConsoleEpoch'] = {
    'TypeOK', 'VisibleRequiresCapability', 'OnlyCurrentScopeVisible',
    'SingleCurrentChain', 'ReadbackOnlyAfterAck', 'WriteNoticeRequiresAck',
}
REQUIRED_MUTANTS['SimpleDBConsoleEpoch'] = {'ReadBackAfterRejectedPut'}
REQUIRED_SOURCE_SCOPES['SimpleDBConsoleEpoch'] = {
    'internal/server/server.go', 'internal/server/web/app.js',
    'tools/console/src/console-navigation.mjs', 'tools/console/src/main.jsx',
    'tools/console/src/simpledb-client.mjs', 'tools/console/src/simpledb.jsx',
}

BASE_MODELS.add('RDSPrivatePostgresTopology')
BASE_INVARIANTS['RDSPrivatePostgresTopology'] = {
    'TypeOK', 'LocalStartupRequired', 'AuthorityBeforeNative', 'LegacyConfigurationPreserved',
    'OwnedTopologyBeforeWrite', 'AtomicRefusal', 'ConfigurationOnly',
}
REQUIRED_MUTANTS['RDSPrivatePostgresTopology'] = {
    'AllowUntrustedStartup', 'ReadBeforeAuthority', 'RequireTopologyByDefault',
    'IgnoreTopology', 'PersistRefusedUpdate', 'AdvertiseEndpoint',
}
REQUIRED_SOURCE_SCOPES['RDSPrivatePostgresTopology'] = {
    'cmd/simulator/main.go', 'internal/aws/catalog/engine.go',
    'internal/aws/catalog/rds_private_postgres_topology.go', 'internal/aws/catalog/semantics.go',
    'internal/aws/rds_private_postgres_topology.go', 'internal/server/sakura_provider.go',
    'internal/server/server.go',
}

BASE_MODELS.add('RDSOwnedPostgresRuntime')
BASE_INVARIANTS['RDSOwnedPostgresRuntime'] = {
    'TypeOK', 'NoWorkWithoutPin', 'ReadyNeedsOwnedSCRAM', 'NoProofAfterRevocation',
    'CleanupAfterDrain', 'UncertaintyRetainsWorkspace',
}
REQUIRED_MUTANTS['RDSOwnedPostgresRuntime'] = {
    'UnpinnedWorkspace', 'ReadyBeforeProof', 'ReplyAfterRevocation',
    'CleanBeforeDrain', 'DiscardUnknownAcquisition',
}
REQUIRED_SOURCE_SCOPES['RDSOwnedPostgresRuntime'] = {
    'internal/rdsruntime/bundle_linux_amd64.go', 'internal/rdsruntime/runtime_linux_amd64.go',
}

BASE_MODELS.add('RDSOwnedOperatorComposition')
BASE_INVARIANTS['RDSOwnedOperatorComposition'] = {
    'TypeOK',
    'MixedRefusesBeforeEffects',
    'OwnedAdmissionRequiresPreflight',
    'DefaultRemainsMetadata',
    'IndependentClosersAttempted',
    'ObservedJoinBeforeReturn',
    'DebtKeepsSQLite',
    'CleanAttemptsSQLiteClose',
    'ReportsCloseCauses',
}
REQUIRED_MUTANTS['RDSOwnedOperatorComposition'] = {
    'AllowMixedMode',
    'IgnoreLocalScope',
    'IgnoreBundlePin',
    'SelectOwnerByDefault',
    'SkipLambdaAfterDebt',
    'SkipAppEngineAfterDebt',
    'SkipHealthWait',
    'CloseDespiteDebt',
    'RetainCleanStore',
    'SuppressOwnerError',
    'SuppressIndependentErrorsOnDebt',
}
REQUIRED_SOURCE_SCOPES['RDSOwnedOperatorComposition'] = {
    'cmd/simulator/main.go',
    'cmd/simulator/rds_owned_config.go',
    'internal/server/battle_runtime_unix.go',
    'internal/server/rds_owned_operator.go',
    'internal/server/rds_owned_operator_linux_amd64.go',
    'internal/server/rds_owned_operator_unsupported.go',
    'internal/server/sakura_provider.go',
    'internal/server/server.go',
}

BASE_MODELS.add('RDSOwnedGenerationFence')
BASE_INVARIANTS['RDSOwnedGenerationFence'] = {
    'TypeOK', 'LaunchNeedsCommittedAuthority', 'AttachNeedsCurrent',
    'FencedGenerationCannotChange', 'UncertainCleanupRemainsFenced',
    'NoPublishedEndpoint', 'InvalidModifyKeepsOwner',
}
REQUIRED_MUTANTS['RDSOwnedGenerationFence'] = {
    'ReserveWithoutAuthority', 'AttachStale', 'MutateThroughFence',
    'ReleaseOnUncertainCleanup', 'PublishNetwork', 'RetireInvalidModify',
}
REQUIRED_SOURCE_SCOPES['RDSOwnedGenerationFence'] = {
    'internal/aws/catalog/engine.go', 'internal/aws/catalog/rds_owned_runtime_linux_amd64.go',
    'internal/aws/catalog/rds_private_postgres_topology.go', 'internal/aws/catalog/semantics.go',
    'internal/rdsruntime/runtime_linux_amd64.go',
}

# Pin the isolated Entra fixture's admission, output and sensitivity checks
# independently of the mutable registry; this is not a refinement proof.
BASE_MODELS.add('EntraVerificationFixture')
BASE_INVARIANTS['EntraVerificationFixture'] = {
    'FixtureIsolated', 'NumericLoopback', 'ExplicitValidToken',
    'SyntheticTokenOnly', 'ReadOnlyAdmission', 'PublicVerificationOnly',
}
REQUIRED_MUTANTS['EntraVerificationFixture'] = {
    'IgnoreCommand', 'AllowRemote', 'IgnoreTokenOptIn', 'AllowArbitraryIdentity',
    'AllowHTTPWrite', 'AllowForeignHost', 'AllowRemotePeer', 'AllowUnexpectedInput', 'PublishPrivateKey',
}
REQUIRED_SOURCE_SCOPES['EntraVerificationFixture'] = {
    'cmd/simulator/main.go', 'cmd/simulator/azure_entra_fixture.go',
    'internal/azure/entra/verification_fixture.go',
}

BASE_MODELS.add('EC2DetachedNetworkConsole')
BASE_INVARIANTS['EC2DetachedNetworkConsole'] = {'TypeOK', 'AdmittedNativeOnly', 'OnlyCurrentScope', 'VerifiedWriteOnly', 'ScopeChangeFenced', 'SiblingLeasePreserved', 'LeaseUntilReadback'}
REQUIRED_MUTANTS['EC2DetachedNetworkConsole'] = {'AdmitUnverifiedOwner', 'AcceptLateRead', 'ReportUnverified', 'ReportBeforeAck', 'NavigateWhileSaving', 'ReleaseSiblingLease', 'ReleaseOnReceipt', 'SkipRouteTableLease'}
REQUIRED_SOURCE_SCOPES['EC2DetachedNetworkConsole'] = {'internal/server/web/app.js', 'tools/console/src/ec2-readonly.jsx', 'tools/console/src/main.jsx', 'tools/console/src/ec2-native-security-groups.mjs', 'tools/console/src/ec2-vpc-security-groups.jsx', 'tools/console/src/ec2-network-acls.mjs', 'tools/console/src/ec2-vpc-network-acls.jsx', 'tools/console/src/ec2-native-route-tables.mjs', 'tools/console/src/ec2-vpc-native-route-tables.jsx', 'internal/server/server.go'}

BASE_MODELS.add('EC2NativeRouteAssociationLifecycle')
BASE_INVARIANTS['EC2NativeRouteAssociationLifecycle'] = {
    'TypeOK',
    'OneBinding',
    'LegacyAndPeerFrame',
    'RegionalBindings',
    'SameVPC',
    'ExactPairAuthority',
    'CommitFrame',
    'CreateOrReplay',
    'ExactRemoval',
    'MissingIsOpaque',
    'ParentSafety',
    'LiveEndpoints',
    'ScopedExplicitRead',
}
REQUIRED_MUTANTS['EC2NativeRouteAssociationLifecycle'] = {
    'MissingDecision',
    'SkipTableAuthority',
    'SkipSubnetAuthority',
    'IgnoreStoredRemovalPair',
    'AdoptCloudFormationPair',
    'RemoveCloudFormationBinding',
    'AllowCrossVPC',
    'AllowCrossRegion',
    'DenyAllEligibleCreates',
    'DenyAllEligibleRemovals',
    'SecondBinding',
    'LoseRetryIdentity',
    'RemoveSiblingOnSameTable',
    'AllowAttachedTableDelete',
    'CascadeAttachedSubnetDelete',
    'TreatAbortAsCommit',
    'RevealUnknownToOrdinaryCaller',
    'InventMain',
    'ProjectPeerRegion',
}
REQUIRED_SOURCE_SCOPES['EC2NativeRouteAssociationLifecycle'] = {
    'internal/aws/ec2_edge_association.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_route_association_native_query.go',
    'internal/aws/ec2_route_association_native_store.go',
    'internal/aws/ec2_route_tables_native.go',
    'internal/aws/ec2_route_tables_read.go',
    'internal/aws/ec2_subnet_native.go',
    'internal/aws/ec2_vpc.go',
}

BASE_MODELS.add('EC2NativeRouteTableLifecycle')
BASE_INVARIANTS['EC2NativeRouteTableLifecycle'] = {'TypeOK', 'GrantAtomic', 'NativeParentOnly', 'ParentDependency', 'LegacyPreserved', 'RetiredNotRecreated', 'LiveReceiptMatches', 'ReplayBindsIntent', 'ReadScoped'}
REQUIRED_MUTANTS['EC2NativeRouteTableLifecycle'] = {'IgnoreAllocatedGrant', 'AdoptCFNParent', 'RetireParentWithChild', 'DeleteCFNTable', 'ReplayResurrectsTombstone', 'LoseReceipt', 'ReplayIgnoresIntent', 'ReadOtherRegion'}
REQUIRED_SOURCE_SCOPES['EC2NativeRouteTableLifecycle'] = {'internal/aws/cloudformation.go', 'internal/aws/ec2_read.go', 'internal/aws/ec2_route_tables_native.go', 'internal/aws/ec2_route_tables_native_query.go', 'internal/aws/ec2_route_tables_read.go', 'internal/aws/ec2_vpc.go'}

BASE_MODELS.add('EC2DetachedSecurityGroupRules')
BASE_INVARIANTS['EC2DetachedSecurityGroupRules'] = {'OwnershipFrame', 'TypeOK', 'DirectionBounds', 'ExactTransition'}
REQUIRED_SOURCE_SCOPES['EC2DetachedSecurityGroupRules'] = {
    'internal/aws/catalog/vpc_security_group_rules.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_security_groups_native_query.go',
    'internal/aws/ec2_security_groups_native_store.go',
    'internal/aws/ec2_security_groups_read.go',
    'internal/aws/ec2_vpc.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-native-security-groups.mjs',
    'tools/console/src/ec2-readonly.jsx',
    'tools/console/src/ec2-vpc-security-groups.jsx',
    'tools/console/src/main.jsx',
}
REQUIRED_MUTANTS['EC2DetachedSecurityGroupRules'] = {
    'IgnoreRegion',
    'AdoptStack',
    'IgnoreActionGrant',
    'AllowOutsideParent',
    'AcknowledgeFailedCommit',
    'AllowDuplicate',
    'AllowMissingRevoke',
    'PermitOverflow',
    'WrongDirection',
    'RetainDeletedRules',
    'InventDefaultEgress',
    'HideSavedEgress',
}

BASE_MODELS.add('EC2NativeVPCChildren')
BASE_INVARIANTS['EC2NativeVPCChildren'] = {'TypeOK', 'GrantAtomic', 'RejectOtherOwner', 'ParentDependency', 'SiblingFrame', 'ReadScoped', 'ReplayNoRecreate', 'ReceiptTracksLiveACL'}
REQUIRED_MUTANTS['EC2NativeVPCChildren'] = {'IgnoreParentGrant', 'IgnoreAllocatedGrant', 'AdoptStackParent', 'DeleteParentWithChildren', 'DeletePeerKinds', 'ReadForeignScope', 'RecreateRetiredACL', 'LoseACLReceipt'}
REQUIRED_SOURCE_SCOPES['EC2NativeVPCChildren'] = {'internal/aws/cloudformation.go', 'internal/aws/ec2_read.go', 'internal/aws/ec2_vpc.go', 'internal/aws/ec2_subnet_native.go', 'internal/aws/ec2_network_acl.go', 'internal/aws/ec2_network_acl_store.go', 'internal/aws/ec2_security_groups_read.go', 'internal/aws/ec2_security_groups_native_query.go', 'internal/aws/ec2_security_groups_native_store.go', 'internal/server/server.go'}

BASE_MODELS.add('EC2NativeSubnetLifecycle')
BASE_INVARIANTS['EC2NativeSubnetLifecycle'] = {'AuthorizedWrites', 'ExactRead', 'Nonoverlap', 'Bounded', 'ExactDelete', 'NativeParent', 'StackUnchanged'}
REQUIRED_MUTANTS['EC2NativeSubnetLifecycle'] = {'AdoptStackParent', 'IgnoreLimit', 'AllowOverlap', 'UseForeignRegion', 'DeleteDependent', 'ReadAllRegions', 'AllowOutsideCIDR', 'DeleteStackOwned', 'SkipParentGrant', 'SkipChildGrant'}
REQUIRED_SOURCE_SCOPES['EC2NativeSubnetLifecycle'] = {'tools/console/src/ec2-native-subnets.mjs', 'internal/aws/ec2_network.go', 'internal/aws/ec2_read.go', 'tools/console/src/ec2-vpc-native-subnets.jsx', 'internal/aws/ec2_subnet_native.go', 'internal/aws/ec2_local_subnets.go', 'internal/aws/ec2_vpc.go', 'tools/console/src/ec2-readonly.jsx', 'internal/server/web/app.js', 'tools/console/src/main.jsx', 'internal/server/server.go'}
BASE_MODELS.add('EC2TemplatePreviewEpoch')
BASE_INVARIANTS['EC2TemplatePreviewEpoch'] = {'TypeOK', 'OrdinaryPreview', 'BoundedDraft', 'FixedDeclarationRead', 'OnlyCurrentIdentity', 'OnlyCurrentRegion', 'OnlyCurrentDraft', 'NoClosedOrHandoffResult', 'EvidencePreserved', 'NoReturnedValues'}
REQUIRED_MUTANTS['EC2TemplatePreviewEpoch'] = {'AdmitClosed', 'AdmitHandoff', 'OversizeDraft', 'AllowMutation', 'AllowTemplateURL', 'AcceptStaleIdentity', 'AcceptStaleRegion', 'AcceptStaleDraft', 'AcceptAfterClose', 'AcceptAfterHandoff', 'RetainOldDraft', 'RefusalAsAccepted', 'InvalidAsAccepted', 'MalformedAsAccepted', 'ShowReturnedValue'}
REQUIRED_SOURCE_SCOPES['EC2TemplatePreviewEpoch'] = {'internal/server/web/app.js', 'tools/console/src/ec2-readonly.jsx', 'tools/console/src/ec2-template-preview.jsx', 'tools/console/src/ec2-template-preview.mjs', 'tools/console/src/main.jsx'}
BASE_MODELS.add('EC2RouteTableConsoleEpoch')
BASE_INVARIANTS['EC2RouteTableConsoleEpoch'] = {'TypeOK', 'EligibleRead', 'FixedRead', 'CurrentIdentity', 'CurrentRegion', 'CurrentTarget', 'CurrentRevision', 'CurrentGate', 'StatusIsEvidence', 'DefaultIsRecorded', 'AssociationIsExplicit', 'NoImplicitMain', 'CurrentSubnet', 'ValidSubnetRequest'}
REQUIRED_MUTANTS['EC2RouteTableConsoleEpoch'] = {'UnsignedRead', 'UnadvertisedRead', 'HandoffRead', 'NativeRead', 'UnverifiedRead', 'OfferWrongOperation', 'AcceptOldPrincipal', 'AcceptOldRegion', 'AcceptOldVPC', 'AcceptOldRevision', 'AcceptOldGate', 'KeepPreviousPrincipal', 'IncludeForeignRows', 'MaskRefusalAsEmpty', 'InventDefault', 'InventAssociation', 'InventMain', 'AcceptOldSubnet', 'QueryIncompleteSubnet', 'MaskNonmatchingSubnetResponse'}
REQUIRED_SOURCE_SCOPES['EC2RouteTableConsoleEpoch'] = {'internal/server/server.go', 'internal/server/web/app.js', 'tools/console/src/ec2-readonly.jsx', 'tools/console/src/ec2-response.mjs', 'tools/console/src/ec2-route-tables.mjs', 'tools/console/src/ec2-vpc-route-tables.jsx', 'tools/console/src/main.jsx'}
BASE_MODELS.add('EC2RouteTableRead')
BASE_INVARIANTS['EC2RouteTableRead'] = {'TypeOK', 'Admission', 'BoundSnapshot', 'SameVPC', 'TypedDefault', 'ExplicitOnly', 'CurrentDefault', 'FilterMatchesExplicit'}
REQUIRED_MUTANTS['EC2RouteTableRead'] = {'AllowUnknownAction', 'SkipIAM', 'AllowInstanceScope', 'SkipRegion', 'DropDeclaration', 'DropOwnership', 'DropStoredRows', 'AllowLossyXML', 'CrossVPCSubnet', 'CrossVPCGateway', 'InventAssociation', 'InventMain', 'ShowRemovedRoute', 'IgnoreMalformedFlag', 'AdmitMalformedSelector', 'ReturnUnmatchedTable', 'ReturnImplicitSubnetTable'}
REQUIRED_SOURCE_SCOPES['EC2RouteTableRead'] = {'internal/aws/ec2_read.go', 'internal/aws/ec2_route_tables_read.go', 'internal/aws/ec2_vpc.go'}

BASE_MODELS.add('EC2SecurityGroupRead')
BASE_INVARIANTS['EC2SecurityGroupRead'] = {'OperationAdmission', 'CanonicalGroup', 'TypeOK', 'AuthorizedRegionalRead', 'CurrentIngress', 'FaithfulXML', 'CanonicalParent'}
REQUIRED_MUTANTS['EC2SecurityGroupRead'] = {'AllowInstanceHandoff', 'MissingParentDeclaration', 'AllowUnknownOperation', 'MissingAuthorization', 'MissingParentRow', 'MissingRegion', 'MissingGroupBinding', 'MissingParentClaim', 'AllowLossyXML', 'UseStaleTemplateIngress'}
REQUIRED_SOURCE_SCOPES['EC2SecurityGroupRead'] = {'internal/aws/ec2_read.go', 'internal/aws/ec2_security_groups_read.go', 'internal/aws/ec2_vpc.go'}
BASE_MODELS.add('EC2ReadDiscovery')
BASE_INVARIANTS['EC2ReadDiscovery'] = {'TypeOK', 'AuthorizedRead', 'RegionBound', 'OwnedRead'}
REQUIRED_MUTANTS['EC2ReadDiscovery'] = {'MissingAllow', 'MissingDeny', 'MissingRegion', 'MissingOwner'}
REQUIRED_SOURCE_SCOPES['EC2ReadDiscovery'] = {'internal/aws/ec2_read.go', 'internal/aws/ssm.go', 'internal/server/server.go'}

# Independent Lambda execution-role bridge decision source. These fixed sets
# must not be derived from the mutable registry, which this gate validates.
BASE_MODELS.add('LambdaSourceEdit')
BASE_INVARIANTS['LambdaSourceEdit'] = {'PreservedPackage', 'AuthorizedWrite', 'TypeOK', 'FreshWrite', 'ValidWrite', 'AuthorizedRead'}
REQUIRED_MUTANTS['LambdaSourceEdit'] = {'ReadWithoutGrant', 'InvalidWrite', 'StaleWrite', 'LoseOtherEntries', 'WriteWithoutGrant'}
REQUIRED_SOURCE_SCOPES['LambdaSourceEdit'] = {'internal/aws/lambda_source.go'}

BASE_MODELS.add('LambdaExecutionRoleBridge')
BASE_INVARIANTS['LambdaExecutionRoleBridge'] = {'TypeOK', 'NoCallerEscalation', 'NoCallerNarrowing', 'CanceledNotDispatched'}
REQUIRED_MUTANTS['LambdaExecutionRoleBridge'] = {'InheritCallerSession', 'IntersectCallerSession', 'DispatchAfterCancel'}
REQUIRED_SOURCE_SCOPES['LambdaExecutionRoleBridge'] = {'internal/aws/lambda_bridge.go', 'internal/aws/lambda_bridge_s3.go', 'internal/aws/bridge/boto3.py', 'internal/aws/lambda_bridge_test.go', 'internal/aws/lambda_bridge_cancel_test.go', 'internal/aws/apirouting/response.go', 'internal/aws/lambda_http.go', 'internal/aws/lambda_http_test.go', 'internal/aws/guesthttp/guesthttp.go', 'internal/aws/bridge/http/__init__.py', 'internal/aws/bridge/http/client.py'}

class GateError(ValueError):
    pass



def digest(data):
    return hashlib.sha256(data).hexdigest()


def require(condition, message):
    if not condition:
        raise GateError(message)


def load_json(data):
    def unique(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, 'duplicate JSON field')
            result[key] = value
        return result
    def reject_constant(value):
        raise GateError('non-finite JSON constant: ' + value)
    return json.loads(data, object_pairs_hook=unique, parse_constant=reject_constant)


def asset(root, name):
    require(isinstance(name, str) and name and not Path(name).is_absolute(), 'asset path must be relative')
    path = root / name
    require(path.resolve().is_relative_to(root.resolve()) and not path.is_symlink(), 'asset escapes repository')
    require(path.is_file() and path.stat().st_size > 0, 'missing or empty asset: ' + name)
    return path


def invariants(config, model_name=None):
    # Deliberately small CFG grammar: named invariants, init/next/specification,
    # Boolean deadlock setting and finite literal constant assignments only.
    # Views/constraints/substitutions cannot silently become fake invariants or
    # prune checked behavior. The one explicit Azure binding below supplies a
    # trusted finite owner function, never an invariant/operator constraint.
    # Registry metadata cannot grant additional substitution permissions.
    names, constants = [], False
    owner_binding_seen = False
    literal = r'(?:[A-Za-z][A-Za-z0-9_]*|[0-9]+|"(?:[^"\\]|\\.)*")'
    value = rf'(?:{literal}|\{{(?:\s*{literal}(?:\s*,\s*{literal})*\s*)?\}})'
    assignment = re.compile(rf'^[A-Za-z][A-Za-z0-9_]*\s*=\s*{value}$')
    def constant_assignment(text):
        nonlocal owner_binding_seen
        if assignment.fullmatch(text):
            return True
        if model_name == 'AzureBlobState' and re.fullmatch(r'Owners\s*<-\s*AccountOwners', text) and not owner_binding_seen:
            owner_binding_seen = True
            return True
        return False
    for raw in config.splitlines():
        line = raw.split('\\*', 1)[0].strip()
        if not line:
            continue
        words = line.split()
        if words[0] in ('INVARIANT', 'INVARIANTS'):
            require(len(words) > 1 and all(IDENTIFIER.fullmatch(n) and n not in CFG_KEYWORDS for n in words[1:]), 'invalid named invariants')
            names.extend(words[1:])
            constants = False
        elif words[0] in ('INIT', 'NEXT', 'SPECIFICATION'):
            require(len(words) == 2 and IDENTIFIER.fullmatch(words[1]), 'invalid model behavior declaration')
            constants = False
        elif words[0] == 'CHECK_DEADLOCK':
            require(len(words) == 2 and words[1] in ('TRUE', 'FALSE'), 'invalid deadlock setting')
            constants = False
        elif words[0] in ('CONSTANT', 'CONSTANTS'):
            constants = True
            remainder = line[len(words[0]):].strip()
            require(not remainder or constant_assignment(remainder), 'unsupported constant declaration')
        else:
            require(constants and constant_assignment(line), 'unsupported CFG directive or continuation: ' + words[0])
    require(model_name != 'AzureBlobState' or owner_binding_seen, 'Azure finite owner binding is required')
    require(names and len(names) == len(set(names)), 'invalid or absent config invariants')
    return names



# Exact reviewed optional adapter pins, not dependency safety or refinement proof.
GUESTTCP_MODULE_PINS = {'gvisor.dev/gvisor': 'v0.0.0-20260909235104-1db01ca840f4', 'github.com/google/btree': 'v1.1.2', 'golang.org/x/exp': 'v0.0.0-20250711185948-6ae5c78190dc', 'golang.org/x/time': 'v0.15.0'}
GUESTTCP_MODULE_SUMS = {'gvisor.dev/gvisor': ['gvisor.dev/gvisor v0.0.0-20260909235104-1db01ca840f4 h1:IyKvejmukmnokiyneuLVIMiFYlnRJEy2cceShDCA/3Y=', 'gvisor.dev/gvisor v0.0.0-20260909235104-1db01ca840f4/go.mod h1:8aLQqUBHDH8fY5y60lzmwDpMMbQCcT3EBfoSwhfaGCY='], 'github.com/google/btree': ['github.com/google/btree v1.1.2 h1:xf4v41cLI2Z6FxbKm+8Bu+m8ifhj15JuZ9sa0jZCMUU=', 'github.com/google/btree v1.1.2/go.mod h1:qOPhT0dTNdNzV6Z/lhRX0YXUafgPLFUh+gZMl761Gm4='], 'golang.org/x/exp': ['golang.org/x/exp v0.0.0-20250711185948-6ae5c78190dc h1:TS73t7x3KarrNd5qAipmspBDS1rkMcgVG/fS1aRb4Rc=', 'golang.org/x/exp v0.0.0-20250711185948-6ae5c78190dc/go.mod h1:A+z0yzpGtvnG90cToK5n2tu8UJVP2XUATh+r+sfOOOc='], 'golang.org/x/time': ['golang.org/x/time v0.15.0 h1:bbrp8t3bGUeFOx08pvsMYRTCVSMk89u4tKbNOZbp88U=', 'golang.org/x/time v0.15.0/go.mod h1:Y4YMaQmXwGQZoFaVFk4YpCt4FLQMYKZe9oeV/f4MSno=']}

def guesttcp_requirements(source):
    # Deliberately conservative subset of go.mod. Quoted tokens and directives
    # outside this reviewed subset require explicit parser/boundary review.
    clean, index = [], 0
    while index < len(source):
        if source.startswith('//', index):
            end = source.find('\n', index)
            index = len(source) if end < 0 else end
        elif source.startswith('/*', index):
            raise GateError('malformed guesttcp module comment: block comments are unsupported')
        else:
            require(source[index] not in '\"`', 'unsupported quoted guesttcp module token')
            clean.append(source[index])
            index += 1
    declarations, block = {}, False
    seen_directives = set()
    for line in ''.join(clean).splitlines():
        words = line.split()
        if not words:
            continue
        if block and words == [')']:
            block = False
            continue
        if not block:
            directive = words.pop(0)
            require(directive not in ('replace', 'exclude'), 'guesttcp replacement or exclusion requires review')
            if directive in ('module', 'go', 'toolchain'):
                require(len(words) == 1 and directive not in seen_directives and not any(c in words[0] for c in '();'), 'malformed guesttcp module directive')
                seen_directives.add(directive)
                continue
            require(directive == 'require', 'unsupported guesttcp module directive')
            if words == ['(']:
                block = True
                continue
        require(len(words) == 2 and re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._~+/-]*', words[0]) and re.fullmatch(r'v[0-9][A-Za-z0-9.+-]*', words[1]), 'malformed guesttcp module requirement')
        module, version = words
        require(module not in declarations, 'duplicate guesttcp module requirement')
        declarations[module] = version
    require(not block, 'unterminated guesttcp require block')
    require({'module', 'go'} <= seen_directives, 'missing guesttcp module directive')
    return declarations


def validate_guesttcp_module_pins(root, content=None):
    module_text = content['go.mod'].decode() if content is not None else asset(root, 'go.mod').read_text()
    sum_text = content['go.sum'].decode() if content is not None else asset(root, 'go.sum').read_text()
    requirements = guesttcp_requirements(module_text)
    sums = sum_text.splitlines()
    for module, version in GUESTTCP_MODULE_PINS.items():
        require(requirements.get(module) == version, 'guesttcp reviewed module pin changed: ' + module)
        observed = [line for line in sums if line.startswith(module + ' ')]
        require(sorted(observed) == sorted(GUESTTCP_MODULE_SUMS[module]), 'guesttcp reviewed module checksum changed: ' + module)

# Additive constants from independently reviewed, hash-pinned candidate snapshots.
BATTLE_INTEGRATION_EXPECTED = {'CanonicalVMComposition': {'bounds': 'Five disjoint initial modes: one canonical launch, one '
                                      'network ownership operation, one asynchronous creator, or '
                                      'one explicit runtime configuration, or one saved typed '
                                      'provider/Host association and operation. One immutable '
                                      'identity compared with a foreign identity; one '
                                      'cancellation, restart, child, pending stack generation and '
                                      'cleanup. All finite schedules, no depth cutoff.',
                            'mutants': ['UnpinnedPlan',
                                        'ForeignStackPlan',
                                        'UnknownJournalReadback',
                                        'UnwrittenReservation',
                                        'WrongPreparedIdentity',
                                        'ForeignControl',
                                        'RunningBeforeAttachment',
                                        'ForeignAttachment',
                                        'UnknownAttachmentCommit',
                                        'ActivateAfterSeal',
                                        'ForeignAgent',
                                        'UnreadyAgent',
                                        'ForeignPublication',
                                        'LatePublication',
                                        'SkipOwnerJoin',
                                        'SkipTransportJoin',
                                        'AssumeContainment',
                                        'ReleaseBeforeContainment',
                                        'ForeignNetwork',
                                        'MutateLeasedNetwork',
                                        'UnauthorizedSeal',
                                        'ForeignDelete',
                                        'UnqualifiedChildFD',
                                        'UnboundedCreators',
                                        'LateChildPublication',
                                        'RestartRestoresAuthority',
                                        'LoseLateChildDebt',
                                        'UnsupportedPlatform',
                                        'InvalidOperatorFile',
                                        'UnpinnedRuntime',
                                        'ImplicitRuntime',
                                        'ConfiguredAdvertisesReady',
                                        'UntypedProvider',
                                        'UnreadyProvider',
                                        'ForeignProviderService',
                                        'ForeignHostOwner',
                                        'ForeignHostBinding',
                                        'ForeignHostService',
                                        'ReuseSourceNewKey',
                                        'RebindSavedService',
                                        'StartAfterRegistrySeal',
                                        'StartForeignTarget',
                                        'ReadForeignOperation',
                                        'ReadWithoutOperator',
                                        'UnknownPreparedReadback',
                                        'UnwrittenPreparedRecord'],
                            'properties': ['TypeOK',
                                           'PinnedPlan',
                                           'JournalBeforeLaunch',
                                           'PreparedIdentity',
                                           'PausedExactControl',
                                           'ExactAttachment',
                                           'AttachBeforeActivation',
                                           'PrivateAgentReadiness',
                                           'PublicationAdmission',
                                           'IndependentCleanup',
                                           'ObservedContainment',
                                           'ReleaseAfterContainment',
                                           'NetworkOwnership',
                                           'FrozenNetwork',
                                           'AuthorizedDelete',
                                           'CreatorAdmission',
                                           'NoReconstruction',
                                           'UncertainDebtRetained',
                                           'ConfigurationAdmission',
                                           'ConfiguredIsNotReady',
                                           'TypedProvider',
                                           'SavedAssociation',
                                           'NoRebinding',
                                           'SavedOperationAuthority'],
                            'source_scope': ['internal/aws/ec2_cloudformation_adapter_unix.go',
                                             'internal/aws/ec2_cloudformation_runtime_unix.go',
                                             'internal/aws/ec2_completed_guest_unix.go',
                                             'internal/aws/ec2_vm_backend_unix.go',
                                             'internal/aws/ec2_vm_nic_guard.go',
                                             'internal/aws/ec2_vm_nic_unix.go',
                                             'internal/aws/ec2_vm_qga_readiness_unix.go',
                                             'internal/workload/guestbundle/bundle.go',
                                             'internal/workload/guestbundle/embedded.go',
                                             'internal/workload/guestprocess/attempt_unix.go',
                                             'internal/workload/guestprocess/attempt_other.go',
                                             'internal/workload/guestprocess/nic_unix.go',
                                             'internal/workload/guestprocess/process.go',
                                             'internal/workload/guestprocess/process_linux.go',
                                             'internal/workload/guestprocess/process_other.go',
                                             'internal/workload/guestprocess/supervisor_linux.go',
                                             'internal/workload/guestseed/network.go',
                                             'internal/workload/guestseed/seed.go',
                                             'internal/workload/guestvm/control.go',
                                             'internal/workload/guestvm/launch.go',
                                             'internal/workload/guestvm/network.go',
                                             'internal/workload/guestvm/nic_unix.go',
                                             'internal/workload/guestvm/prepare.go',
                                             'internal/workload/guestvm/recover.go',
                                             'internal/workload/qmp/client.go',
                                             'internal/workload/qmp/protocol.go',
                                             'internal/aws/cloudformation_instance.go',
                                             'internal/aws/ec2_instance_cloudformation.go',
                                             'tools/stack-user-data/main.go',
                                             'internal/aws/ec2_web.go',
                                             'internal/aws/ec2_network.go',
                                             'internal/aws/ec2_network_actor.go',
                                             'internal/aws/ec2_network_cloudformation.go',
                                             'cmd/simulator/battle_runtime_unix.go',
                                             'cmd/simulator/battle_runtime_config.go',
                                             'cmd/simulator/battle_runtime_other.go',
                                             'internal/server/battle_runtime_unix.go',
                                             'internal/server/ssm_runtime_capabilities.go',
                                             'internal/server/battle_capabilities_unix.go',
                                             'cmd/simulator/main.go',
                                             'internal/aws/cloudformation.go',
                                             'internal/server/server.go',
                                             'internal/workload/guestprocess/budget_unix.go',
                                             'internal/workload/guestprocess/platform_darwin.go',
                                             'internal/workload/guestprocess/platform_linux.go',
                                             'internal/workload/guestprocess/process_darwin.go',
                                             'internal/workload/guestprocess/supervisor_darwin.go',
                                             'internal/workload/guestprocess/supervisor_entry_other.go',
                                             'internal/workload/guestvm/platform_darwin.go',
                                             'internal/workload/guestvm/platform_linux.go',
                                             'internal/workload/guestvm/platform_other.go',
                                             'cmd/simulator/battle_platform.go',
                                             'internal/server/sakura_provider.go',
                                             'rust/crates/guest/src/lib.rs',
                                             'rust/crates/workload/src/lib.rs']},
 'IAMConditionEvaluation': {'bounds': '15 immutable finite input witnesses, '
                                      'parse/context/match/resolve phases, two context keys, '
                                      'literal/variable/glob representatives, matching explicit '
                                      'Deny and legacy nil-context Deny case. No request loop.',
                            'mutants': ['AdmitOperator',
                                        'AdmitNull',
                                        'AdmitDuplicate',
                                        'AdmitVariable',
                                        'MissingContextAccepted',
                                        'MissingContextDropsDeny',
                                        'RequestContextOverride',
                                        'VariableExpandedAsWildcard',
                                        'EqualsBecomesGlob',
                                        'DenyLosesPrecedence',
                                        'LikeDisabled',
                                        'MissingClauseDropped'],
                            'properties': ['TypeOK',
                                           'StrictAdmission',
                                           'TrustedContextRequired',
                                           'AbsentContextDenyNotDiscarded',
                                           'MissingOrDuplicateKeyRefuses',
                                           'AllTermsRequired',
                                           'ProviderContextOnly',
                                           'VariableIsLiteral',
                                           'EqualityNotGlob',
                                           'ExplicitDenyPrecedence',
                                           'AllowedWitness'],
                            'source_scope': ['internal/core/policy_conditions.go',
                                             'internal/core/policy.go']},
 'InstanceMetadataTokens': {'bounds': 'One instance-owned token slot (abstracts capacity 4096), '
                                      'one request, one foreign token, a role that is absent, untrusted or '
                                      'trusted, time 0..2, lifetime2, '
                                      'TTL1or2. Every finite interleaving; no depth cutoff. '
                                      'Issue/read checks linearize at request admission, not '
                                      'response emission.',
                            'mutants': ['ForeignToken',
                                        'ExpiredToken',
                                        'CredentialEndpoint',
                                        'UntrustedRole',
                                        'SignedDocument',
                                        'WrongReadMethod',
                                        'WrongTokenMethod',
                                        'InvalidTTL',
                                        'ForwardedToken',
                                        'RandomFailure',
                                        'IssueAfterClose',
                                        'ReadAfterClose',
                                        'UnboundedExpiry'],
                            'properties': ['TypeOK',
                                           'TokenAdmission',
                                           'InstanceBoundRead',
                                           'NoCredentials',
                                           'NoSignedDocument',
                                           'BoundedExpiry'],
                            'source_scope': ['internal/aws/ec2_metadata_service_unix.go',
                                             'internal/aws/ec2_instance_alias.go',
                                             'internal/aws/ec2_instance_api.go']},
 'NativeCommandIssuer': {'bounds': 'Three disjoint finite scenarios: one parent '
                                   'intent/token/worker with two delivery opportunities and a '
                                   'single crash/restart, two lease incarnations and three reply '
                                   'classes; three immutable policy revisions for document+target; '
                                   'one two-item page with one append or binding/expiry/record '
                                   'change.',
                         'mutants': ['IgnoreOwnerSeal',
                                     'IgnoreLeaseIncarnation',
                                     'OrphanWorkerRestart',
                                     'InventSuccessFromLostReply',
                                     'InventSuccessFromPending',
                                     'MixedPolicyRevisions',
                                     'ReserveAfterEffect',
                                     'DuplicateGuestEffect',
                                     'PageRole',
                                     'PageRegion',
                                     'PageFilter',
                                     'PageSize',
                                     'PageExpiry',
                                     'PageRetainedRequest',
                                     'PageUsesLiveItems'],
                         'properties': ['TypeOK',
                                        'ReservationBeforeEffect',
                                        'AtMostOneEffect',
                                        'CurrentOwnerFence',
                                        'RestartNoWorker',
                                        'WorkerRequiresReservation',
                                        'NoReplayAfterRestart',
                                        'KnownExitOnly',
                                        'NoCleanupFromLostReply',
                                        'JoinAfterPublication',
                                        'SinglePolicySnapshot',
                                        'PageScope',
                                        'PageRecordRevalidated',
                                        'PageSnapshotImmutable'],
                         'source_scope': ['internal/aws/ec2_command_backend_unix.go',
                                          'internal/aws/ssm_commands_native.go',
                                          'internal/aws/ssm_commands_native_state.go',
                                          'internal/aws/ssm_commands_native_wire.go']},
 'OwnedClockQualification': {'bounds': 'One owned process and pending sample, two process '
                                       'incarnations, logical time0..5, expiry4 and original '
                                       'deadline3; Boolean namespace/FD/platform/cryptographic '
                                       'witnesses; one retained command.',
                             'mutants': ['ArbitraryHTTPProof',
                                         'ForeignNamespace',
                                         'UncheckedInheritedFD',
                                         'UnsupportedPlatform',
                                         'SampleWrongIncarnation',
                                         'WrongSampleMAC',
                                         'ReplayedSampleNonce',
                                         'ForeignSampleDomain',
                                         'UnboundedSample',
                                         'ExpiredSample',
                                         'LateSampleAfterStop',
                                         'WrongResponseMAC',
                                         'ReplayedResponseNonce',
                                         'ForeignResponseDomain',
                                         'ChangedResponseRequest',
                                         'StopKeepsQualification',
                                         'V1WallAccepted',
                                         'StartAfterOwnerRotation',
                                         'UnqualifiedStart',
                                         'RenewAtReceipt',
                                         'RoundDeadlineLater',
                                         'ExpiredReadBlocked',
                                         'ReadAfterStop',
                                         'ReadAfterRotation'],
                             'properties': ['TypeOK',
                                            'OwnedProof',
                                            'QualifiedOnlyCurrent',
                                            'AuthenticatedResponses',
                                            'StopInvalidates',
                                            'V2Admission',
                                            'ConservativeOriginalDeadline',
                                            'RetainedReadAfterExpiry',
                                            'ReadRequiresCurrentOwner'],
                             'source_scope': ['internal/workload/probeclock/bootstrap_linux.go',
                             'internal/workload/probeclock/bootstrap_unix.go',
                             'internal/workload/probeclock/bootstrap_darwin.go',
                             'internal/workload/probeclock/clock_darwin.go',
                                              'internal/workload/probeclock/bootstrap_other.go',
                                              'internal/workload/probeclock/clock.go',
                                              'internal/workload/probeclock/clock_linux.go',
                                              'internal/workload/probeclock/clock_other.go',
                                              'internal/workload/probeclock/http.go',
                                              'internal/workload/guesttcp/http_probe_command_v2.go',
                                              'cmd/simulator/main.go']},
 'ParticipantSessionLifecycle': {'bounds': 'One session with two driver generations, one Resume '
                                           'per generation, two-valued identity/role/target/origin '
                                           'witnesses, one-use expiring tokens, three '
                                           'independently draining guest tasks, one old relay '
                                           'process that may outlive an unconfirmed end, Boolean '
                                           'reviewed image pin/private channel/explicit opt-in and '
                                           'independent exclusive overlay packaging verdicts. No '
                                           'pruning constraints or fairness.',
                                 'mutants': ['MissingImagePin',
                                             'QGAFallback',
                                             'ImplicitSessionOptIn',
                                             'UnverifiedOverlay',
                                             'OverwriteOverlay',
                                             'StaleChannelToken',
                                             'ExpiredHandoff',
                                             'OperatorAdmission',
                                             'CredentialRebind',
                                             'RoleGenerationRebind',
                                             'TargetRebind',
                                             'CrossOriginChannel',
                                             'RevokedAdmission',
                                             'ChannelReplay',
                                             'ExpiredChannel',
                                             'HandoffReplay',
                                             'WrongHello',
                                             'ReadyAfterClose',
                                             'PublishAfterRevoke',
                                             'ResumeNewDriver',
                                             'ResumeAfterShutdown',
                                             'ExitBeforeDrain',
                                             'ExitOnUncertainClose',
                                             'TerminalBeforeJoin',
                                             'FabricatedExit',
                                             'FreshBeforeJoin',
                                             'GreetingOfOldRelay',
                                             'TakeInstanceInUse'],
                                 'properties': ['TypeOK',
                                                'PreparedEvidence',
                                                'PreparationOptIn',
                                                'PackageEvidence',
                                                'BoundAdmission',
                                                'CurrentAdmission',
                                                'ChannelTokenBinding',
                                                'HandoffExpiry',
                                                'SingleUse',
                                                'HelloEvidence',
                                                'ReadyEvidence',
                                                'NoPostRevokeOutput',
                                                'ResumeKeepsDriver',
                                                'NoResurrection',
                                                'GuestDrainEvidence',
                                                'TerminalEvidence',
                                                'FreshEvidence',
                                                'OneShell',
                                                'UseKeepsInstance',
                                                'RevokeIsNotExit'],
                                 'source_scope': ['guest/ssm-relay/io_linux.go',
                                                  'guest/ssm-relay/main_linux.go',
                                                  'guest/ssm-relay/tenkacloud-session-relay.service',
                                                  'internal/aws/ec2_session_backend_unix.go',
                                                  'internal/aws/ssm_data_channel.go',
                                                  'internal/aws/ssm_session_auth.go',
                                                  'internal/aws/ssm_sessions.go',
                                                  'internal/aws/ssm_sessions_end.go',
                                                  'internal/aws/ssm_sessions_native.go',
                                                  'internal/aws/ssm_sessions_shutdown.go',
                                                  'internal/aws/ssm_sessions_state.go',
                                                  'internal/aws/sts_terminal_binding.go',
                                                  'internal/server/ssm_data_channel.go',
                                                  'internal/server/terminal_channel.go',
                                                  'internal/websocket/websocket.go',
                                                  'internal/server/terminal_handoff.go',
                                                  'internal/server/terminal_json.go',
                                                  'internal/workload/guestsession/driver.go',
                                                  'internal/workload/guestsession/protocol.go',
                                                  'internal/workload/guestvm/session.go',
                                                  'internal/workload/guestvm/platform_darwin.go',
                                                  'internal/workload/guestvm/platform_linux.go',
                                                  'internal/workload/guestvm/platform_other.go',
                                                  'scripts/guest-image/session-overlay.py',
                                                  'internal/aws/ssm.go',
                                                  'internal/aws/sts_signature.go',
                                                  'internal/server/access.go',
                                                  'internal/server/server.go']},
 'TerminalClientEpoch': {'bounds': 'Two sequential mounted components, at most two explicitly '
                                   'invoked native operations, one retained pending response and '
                                   'one current channel with stale-callback input. No fairness or '
                                   'state pruning. Remote result and local disposition '
                                   'independent.',
                         'mutants': ['LateNativeReceipt',
                                     'ReplacementReceipt',
                                     'StaleSocketCallback',
                                     'OpenTokenReplay',
                                     'UnmountedUI',
                                     'ReplacementUI',
                                     'DisposeFabricatesTermination',
                                     'AmbiguousStartRetry',
                                     'DiscardClearsKnownSession'],
                         'properties': ['TypeOK',
                                        'ReceiptEvidence',
                                        'SocketEvidence',
                                        'SingleOpen',
                                        'UIEvidence',
                                        'DisposeNotRemoteTermination',
                                        'NoAutomaticStartRetry',
                                        'DiscardPreservesIdentity'],
                         'source_scope': ['tools/console/src/ssm-terminal-client.mjs',
                                          'tools/console/src/ssm-terminal.jsx',
                                          'tools/console/src/session-manager.jsx',
                                          'tools/console/src/terminal-frames.mjs',
                                          'tools/console/src/terminal-screen.jsx',
                                          'tools/console/src/main.jsx',
                                          'internal/server/web/app.js']}}
BATTLE_INTEGRATION_CONFIGS = {'CanonicalVMComposition': 'SPECIFICATION Spec\n'
                           'CHECK_DEADLOCK FALSE\n'
                           'INVARIANTS TypeOK PinnedPlan JournalBeforeLaunch PreparedIdentity '
                           'PausedExactControl ExactAttachment AttachBeforeActivation '
                           'PrivateAgentReadiness PublicationAdmission IndependentCleanup '
                           'ObservedContainment ReleaseAfterContainment NetworkOwnership '
                           'FrozenNetwork AuthorizedDelete CreatorAdmission NoReconstruction '
                           'UncertainDebtRetained ConfigurationAdmission ConfiguredIsNotReady '
                           'TypedProvider SavedAssociation NoRebinding SavedOperationAuthority\n',
 'IAMConditionEvaluation': 'SPECIFICATION Spec\n'
                           'CHECK_DEADLOCK FALSE\n'
                           'INVARIANT TypeOK\n'
                           'INVARIANT StrictAdmission\n'
                           'INVARIANT TrustedContextRequired\n'
                           'INVARIANT AbsentContextDenyNotDiscarded\n'
                           'INVARIANT MissingOrDuplicateKeyRefuses\n'
                           'INVARIANT AllTermsRequired\n'
                           'INVARIANT ProviderContextOnly\n'
                           'INVARIANT VariableIsLiteral\n'
                           'INVARIANT EqualityNotGlob\n'
                           'INVARIANT ExplicitDenyPrecedence\n'
                           'INVARIANT AllowedWitness\n',
 'InstanceMetadataTokens': 'SPECIFICATION Spec\n'
                           'CHECK_DEADLOCK FALSE\n'
                           'INVARIANTS TypeOK TokenAdmission InstanceBoundRead NoCredentials NoSignedDocument '
                           'BoundedExpiry\n',
 'NativeCommandIssuer': 'SPECIFICATION Spec\n'
                        'CHECK_DEADLOCK FALSE\n'
                        'INVARIANT TypeOK\n'
                        'INVARIANT ReservationBeforeEffect\n'
                        'INVARIANT AtMostOneEffect\n'
                        'INVARIANT CurrentOwnerFence\n'
                        'INVARIANT RestartNoWorker\n'
                        'INVARIANT WorkerRequiresReservation\n'
                        'INVARIANT NoReplayAfterRestart\n'
                        'INVARIANT KnownExitOnly\n'
                        'INVARIANT NoCleanupFromLostReply\n'
                        'INVARIANT JoinAfterPublication\n'
                        'INVARIANT SinglePolicySnapshot\n'
                        'INVARIANT PageScope\n'
                        'INVARIANT PageRecordRevalidated\n'
                        'INVARIANT PageSnapshotImmutable\n',
 'OwnedClockQualification': 'INIT Init\n'
                            'NEXT Next\n'
                            'CHECK_DEADLOCK FALSE\n'
                            'INVARIANT TypeOK\n'
                            'INVARIANT OwnedProof\n'
                            'INVARIANT QualifiedOnlyCurrent\n'
                            'INVARIANT AuthenticatedResponses\n'
                            'INVARIANT StopInvalidates\n'
                            'INVARIANT V2Admission\n'
                            'INVARIANT ConservativeOriginalDeadline\n'
                            'INVARIANT RetainedReadAfterExpiry\n'
                            'INVARIANT ReadRequiresCurrentOwner\n',
 'ParticipantSessionLifecycle': 'INIT Init\n'
                                'NEXT Next\n'
                                'CHECK_DEADLOCK FALSE\n'
                                'INVARIANT TypeOK\n'
                                'INVARIANT PreparedEvidence\n'
                                'INVARIANT PreparationOptIn\n'
                                'INVARIANT PackageEvidence\n'
                                'INVARIANT BoundAdmission\n'
                                'INVARIANT CurrentAdmission\n'
                                'INVARIANT ChannelTokenBinding\n'
                                'INVARIANT HandoffExpiry\n'
                                'INVARIANT SingleUse\n'
                                'INVARIANT HelloEvidence\n'
                                'INVARIANT ReadyEvidence\n'
                                'INVARIANT NoPostRevokeOutput\n'
                                'INVARIANT ResumeKeepsDriver\n'
                                'INVARIANT NoResurrection\n'
                                'INVARIANT GuestDrainEvidence\n'
                                'INVARIANT TerminalEvidence\n'
                                'INVARIANT FreshEvidence\n'
                                'INVARIANT OneShell\n'
                                'INVARIANT UseKeepsInstance\n'
                                'INVARIANT RevokeIsNotExit\n',
 'TerminalClientEpoch': 'INIT Init\n'
                        'NEXT Next\n'
                        'CHECK_DEADLOCK FALSE\n'
                        'INVARIANT TypeOK\n'
                        'INVARIANT ReceiptEvidence\n'
                        'INVARIANT SocketEvidence\n'
                        'INVARIANT SingleOpen\n'
                        'INVARIANT UIEvidence\n'
                        'INVARIANT DisposeNotRemoteTermination\n'
                        'INVARIANT NoAutomaticStartRetry\n'
                        'INVARIANT DiscardPreservesIdentity\n'}
for _name, _pins in BATTLE_INTEGRATION_EXPECTED.items():
    BASE_MODELS.add(_name)
    BASE_INVARIANTS[_name] = set(_pins['properties'])
    REQUIRED_MUTANTS[_name] = set(_pins['mutants'])
    REQUIRED_SOURCE_SCOPES[_name] = set(_pins['source_scope'])

BATTLE_INTEGRATION_MUTATIONS = {'CanonicalVMComposition': [{'edits': [{'count': 1,
                                        'new': '/\\ sameStack /\\ Valid',
                                        'old': '/\\ pinned /\\ sameStack /\\ Valid'}],
                             'expect_invariant': 'PinnedPlan',
                             'id': 'UnpinnedPlan'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ pinned /\\ Valid',
                                        'old': '/\\ pinned /\\ sameStack /\\ Valid'}],
                             'expect_invariant': 'PinnedPlan',
                             'id': 'ForeignStackPlan'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ Valid /\\ intentWrite',
                                        'old': '/\\ Valid /\\ intentWrite /\\ intentReadback'}],
                             'expect_invariant': 'JournalBeforeLaunch',
                             'id': 'UnknownJournalReadback'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ Valid /\\ intentReadback',
                                        'old': '/\\ Valid /\\ intentWrite /\\ intentReadback'}],
                             'expect_invariant': 'JournalBeforeLaunch',
                             'id': 'UnwrittenReservation'},
                            {'edits': [{'count': 1,
                                        'new': 's.phase="reserved" /\\ Valid',
                                        'old': 's.phase="reserved" /\\ exact /\\ Valid'}],
                             'expect_invariant': 'PreparedIdentity',
                             'id': 'WrongPreparedIdentity'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ stopped /\\ Valid',
                                        'old': '/\\ exact /\\ stopped /\\ Valid'}],
                             'expect_invariant': 'PausedExactControl',
                             'id': 'ForeignControl'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ exact /\\ Valid',
                                        'old': '/\\ exact /\\ stopped /\\ Valid'}],
                             'expect_invariant': 'PausedExactControl',
                             'id': 'RunningBeforeAttachment'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ ack /\\ Valid',
                                        'old': '/\\ exact /\\ ack /\\ Valid'}],
                             'expect_invariant': 'ExactAttachment',
                             'id': 'ForeignAttachment'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ exact /\\ Valid',
                                        'old': '/\\ exact /\\ ack /\\ Valid'}],
                             'expect_invariant': 'ExactAttachment',
                             'id': 'UnknownAttachmentCommit'},
                            {'edits': [{'count': 1,
                                        'new': 's.phase="attached" /\\ s.live',
                                        'old': 's.phase="attached" /\\ Valid'}],
                             'expect_invariant': 'AttachBeforeActivation',
                             'id': 'ActivateAfterSeal'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ ready /\\ Valid',
                                        'old': '/\\ exact /\\ ready /\\ Valid'}],
                             'expect_invariant': 'PrivateAgentReadiness',
                             'id': 'ForeignAgent'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ exact /\\ Valid',
                                        'old': '/\\ exact /\\ ready /\\ Valid'}],
                             'expect_invariant': 'PrivateAgentReadiness',
                             'id': 'UnreadyAgent'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.pending /\\ s.qga /\\ Valid',
                                        'old': '/\\ s.pending /\\ s.qga /\\ sameGeneration /\\ '
                                               'Valid'}],
                             'expect_invariant': 'PublicationAdmission',
                             'id': 'ForeignPublication'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.pending /\\ s.qga /\\ sameGeneration /\\ '
                                               's.live',
                                        'old': '/\\ s.pending /\\ s.qga /\\ sameGeneration /\\ '
                                               'Valid'}],
                             'expect_invariant': 'PublicationAdmission',
                             'id': 'LatePublication'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.sealed /\\ s.captured /\\ s.transportJoin',
                                        'old': '/\\ s.sealed /\\ s.captured /\\ s.ownerJoin /\\ '
                                               's.transportJoin'}],
                             'expect_invariant': 'IndependentCleanup',
                             'id': 'SkipOwnerJoin'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.sealed /\\ s.captured /\\ s.ownerJoin',
                                        'old': '/\\ s.sealed /\\ s.captured /\\ s.ownerJoin /\\ '
                                               's.transportJoin'}],
                             'expect_invariant': 'IndependentCleanup',
                             'id': 'SkipTransportJoin'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.live /\\ exact /\\ ~s.contained',
                                        'old': '/\\ s.live /\\ exact /\\ observed /\\ '
                                               '~s.contained'}],
                             'expect_invariant': 'ObservedContainment',
                             'id': 'AssumeContainment'},
                            {'edits': [{'count': 1,
                                        'new': 's.mode="launch" /\\ s.localDrained /\\ s.live /\\ '
                                               '~s.released',
                                        'old': 's.mode="launch" /\\ s.contained /\\ s.live /\\ '
                                               '~s.released'}],
                             'expect_invariant': 'ReleaseAfterContainment',
                             'id': 'ReleaseBeforeContainment'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ valid',
                                        'old': '/\\ same /\\ valid'}],
                             'expect_invariant': 'NetworkOwnership',
                             'id': 'ForeignNetwork'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ ~s.mutated',
                                        'old': '/\\ ~s.mutated /\\ (~same \\/ ~s.held)'}],
                             'expect_invariant': 'FrozenNetwork',
                             'id': 'MutateLeasedNetwork'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ same /\\ ~s.sealed',
                                        'old': '/\\ authorized /\\ same /\\ ~s.sealed'}],
                             'expect_invariant': 'AuthorizedDelete',
                             'id': 'UnauthorizedSeal'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ authorized /\\ ~s.sealed',
                                        'old': '/\\ authorized /\\ same /\\ ~s.sealed'}],
                             'expect_invariant': 'AuthorizedDelete',
                             'id': 'ForeignDelete'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ Valid /\\ budget',
                                        'old': '/\\ Valid /\\ validFD /\\ budget'}],
                             'expect_invariant': 'CreatorAdmission',
                             'id': 'UnqualifiedChildFD'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ Valid /\\ validFD',
                                        'old': '/\\ Valid /\\ validFD /\\ budget'}],
                             'expect_invariant': 'CreatorAdmission',
                             'id': 'UnboundedCreators'},
                            {'edits': [{'count': 1,
                                        'new': 's.phase="returned" /\\ s.live',
                                        'old': 's.phase="returned" /\\ Valid'}],
                             'expect_invariant': 'PublicationAdmission',
                             'id': 'LateChildPublication'},
                            {'edits': [{'count': 1,
                                        'new': '!.restarted=TRUE, !.live=TRUE',
                                        'old': '!.restarted=TRUE, !.live=FALSE'}],
                             'expect_invariant': 'NoReconstruction',
                             'id': 'RestartRestoresAuthority'},
                            {'edits': [{'count': 1,
                                        'new': '!.phase="returned", !.debt=FALSE, !.captured=TRUE',
                                        'old': '!.phase="returned", !.captured=TRUE'}],
                             'expect_invariant': 'UncertainDebtRetained',
                             'id': 'LoseLateChildDebt'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ TRUE /\\ strictFile /\\ pin /\\ explicit',
                                        'old': '/\\ platform /\\ strictFile /\\ pin /\\ explicit'}],
                             'expect_invariant': 'ConfigurationAdmission',
                             'id': 'UnsupportedPlatform'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ platform /\\ TRUE /\\ pin /\\ explicit',
                                        'old': '/\\ platform /\\ strictFile /\\ pin /\\ explicit'}],
                             'expect_invariant': 'ConfigurationAdmission',
                             'id': 'InvalidOperatorFile'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ platform /\\ strictFile /\\ TRUE /\\ explicit',
                                        'old': '/\\ platform /\\ strictFile /\\ pin /\\ explicit'}],
                             'expect_invariant': 'ConfigurationAdmission',
                             'id': 'UnpinnedRuntime'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ platform /\\ strictFile /\\ pin /\\ TRUE',
                                        'old': '/\\ platform /\\ strictFile /\\ pin /\\ explicit'}],
                             'expect_invariant': 'ConfigurationAdmission',
                             'id': 'ImplicitRuntime'},
                            {'edits': [{'count': 1,
                                        'new': '!.advertised=TRUE, !.published=TRUE]',
                                        'old': '!.advertised=TRUE]'}],
                             'expect_invariant': 'ConfiguredIsNotReady',
                             'id': 'ConfiguredAdvertisesReady'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ TRUE /\\ ready /\\ services /\\ Valid',
                                        'old': '/\\ typed /\\ ready /\\ services /\\ Valid'}],
                             'expect_invariant': 'TypedProvider',
                             'id': 'UntypedProvider'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ typed /\\ TRUE /\\ services /\\ Valid',
                                        'old': '/\\ typed /\\ ready /\\ services /\\ Valid'}],
                             'expect_invariant': 'TypedProvider',
                             'id': 'UnreadyProvider'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ typed /\\ ready /\\ TRUE /\\ Valid',
                                        'old': '/\\ typed /\\ ready /\\ services /\\ Valid'}],
                             'expect_invariant': 'TypedProvider',
                             'id': 'ForeignProviderService'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ TRUE /\\ exactBinding /\\ exactService',
                                        'old': '/\\ exactOwner /\\ exactBinding /\\ exactService'}],
                             'expect_invariant': 'SavedAssociation',
                             'id': 'ForeignHostOwner'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ exactOwner /\\ TRUE /\\ exactService',
                                        'old': '/\\ exactOwner /\\ exactBinding /\\ exactService'}],
                             'expect_invariant': 'SavedAssociation',
                             'id': 'ForeignHostBinding'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ exactOwner /\\ exactBinding /\\ TRUE',
                                        'old': '/\\ exactOwner /\\ exactBinding /\\ exactService'}],
                             'expect_invariant': 'SavedAssociation',
                             'id': 'ForeignHostService'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ sameService /\\ s.phase="new"',
                                        'old': '/\\ sameKey /\\ sameService /\\ s.phase="new"'}],
                             'expect_invariant': 'NoRebinding',
                             'id': 'ReuseSourceNewKey'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ sameKey /\\ s.phase="new"',
                                        'old': '/\\ sameKey /\\ sameService /\\ s.phase="new"'}],
                             'expect_invariant': 'NoRebinding',
                             'id': 'RebindSavedService'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ ~s.operation /\\ operator /\\ savedBinding /\\ '
                                               's.live',
                                        'old': '/\\ ~s.operation /\\ operator /\\ savedBinding /\\ '
                                               'Valid'}],
                             'expect_invariant': 'SavedOperationAuthority',
                             'id': 'StartAfterRegistrySeal'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ ~s.operation /\\ operator /\\ Valid',
                                        'old': '/\\ ~s.operation /\\ operator /\\ savedBinding /\\ '
                                               'Valid'}],
                             'expect_invariant': 'SavedOperationAuthority',
                             'id': 'StartForeignTarget'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ ~s.observed /\\ operator',
                                        'old': '/\\ ~s.observed /\\ operator /\\ savedBinding'}],
                             'expect_invariant': 'SavedOperationAuthority',
                             'id': 'ReadForeignOperation'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ ~s.observed /\\ savedBinding',
                                        'old': '/\\ ~s.observed /\\ operator /\\ savedBinding'}],
                             'expect_invariant': 'SavedOperationAuthority',
                             'id': 'ReadWithoutOperator'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ Valid /\\ write',
                                        'old': '/\\ Valid /\\ write /\\ readback'}],
                             'expect_invariant': 'JournalBeforeLaunch',
                             'id': 'UnknownPreparedReadback'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ Valid /\\ readback',
                                        'old': '/\\ Valid /\\ write /\\ readback'}],
                             'expect_invariant': 'JournalBeforeLaunch',
                             'id': 'UnwrittenPreparedRecord'}],
 'IAMConditionEvaluation': [{'edits': [{'count': 1,
                                        'new': 'ParseOK(i) == i.defect \\in {"none","operator"}',
                                        'old': 'ParseOK(i) == i.defect="none"'}],
                             'expect_invariant': 'StrictAdmission',
                             'id': 'AdmitOperator'},
                            {'edits': [{'count': 1,
                                        'new': 'ParseOK(i) == i.defect \\in {"none","null"}',
                                        'old': 'ParseOK(i) == i.defect="none"'}],
                             'expect_invariant': 'StrictAdmission',
                             'id': 'AdmitNull'},
                            {'edits': [{'count': 1,
                                        'new': 'ParseOK(i) == i.defect \\in {"none","duplicate"}',
                                        'old': 'ParseOK(i) == i.defect="none"'}],
                             'expect_invariant': 'StrictAdmission',
                             'id': 'AdmitDuplicate'},
                            {'edits': [{'count': 1,
                                        'new': 'ParseOK(i) == i.defect \\in {"none","variable"}',
                                        'old': 'ParseOK(i) == i.defect="none"'}],
                             'expect_invariant': 'StrictAdmission',
                             'id': 'AdmitVariable'},
                            {'edits': [{'count': 1,
                                        'new': 'ContextOK(i) == i.trusted \\/ ~i.deny',
                                        'old': 'ContextOK(i) == i.trusted'}],
                             'expect_invariant': 'TrustedContextRequired',
                             'id': 'MissingContextAccepted'},
                            {'edits': [{'count': 1,
                                        'new': 'Unevaluated(i) == IF FALSE THEN',
                                        'old': 'Unevaluated(i) == IF i.deny THEN'}],
                             'expect_invariant': 'AbsentContextDenyNotDiscarded',
                             'id': 'MissingContextDropsDeny'},
                            {'edits': [{'count': 1,
                                        'new': 'BoundTeam(i) == IF i.team="b" THEN "a" ELSE i.team',
                                        'old': 'BoundTeam(i) == i.team'}],
                             'expect_invariant': 'AllTermsRequired',
                             'id': 'RequestContextOverride'},
                            {'edits': [{'count': 1,
                                        'new': 'THEN (i.resource=i.user \\/ i.user="a*")',
                                        'old': 'THEN i.resource=i.user'}],
                             'expect_invariant': 'VariableIsLiteral',
                             'id': 'VariableExpandedAsWildcard'},
                            {'edits': [{'count': 1,
                                        'new': 'ELSE (i.resource=i.pattern \\/ i.pattern="a*")',
                                        'old': 'ELSE i.resource=i.pattern'}],
                             'expect_invariant': 'EqualityNotGlob',
                             'id': 'EqualsBecomesGlob'},
                            {'edits': [{'count': 1,
                                        'new': 'IF s.input.deny THEN "allowed"',
                                        'old': 'IF s.input.deny THEN "explicitDeny"'}],
                             'expect_invariant': 'ExplicitDenyPrecedence',
                             'id': 'DenyLosesPrecedence'},
                            {'edits': [{'count': 1,
                                        'new': 'FALSE',
                                        'old': 'i.resource \\in {"a","abc"}'}],
                             'expect_invariant': 'AllowedWitness',
                             'id': 'LikeDisabled'},
                            {'edits': [{'count': 1,
                                        'new': '(KeyOK(i) /\\ BoundTeam(i) \\in {"a","c"} /\\ '
                                               'Match(i)) \\/ i.team="missing"',
                                        'old': 'KeyOK(i) /\\ BoundTeam(i) \\in {"a","c"} /\\ '
                                               'Match(i)'}],
                             'expect_invariant': 'MissingOrDuplicateKeyRefuses',
                             'id': 'MissingClauseDropped'}],
 'InstanceMetadataTokens': [{'edits': [{'count': 1,
                                        'new': 'TRUE /\\ s.now<s.expires',
                                        'old': 'token \\in s.tokens /\\ s.now<s.expires'}],
                             'expect_invariant': 'InstanceBoundRead',
                             'id': 'ForeignToken'},
                            {'edits': [{'count': 1,
                                        'new': 'token \\in s.tokens',
                                        'old': 'token \\in s.tokens /\\ s.now<s.expires'}],
                             'expect_invariant': 'InstanceBoundRead',
                             'id': 'ExpiredToken'},
                            {'edits': [{'count': 1,
                                        'new': ' /\\ path \\in Paths(role) \\cup {"credentials"}\n',
                                        'old': ' /\\ path \\in Paths(role)\n'}],
                             'expect_invariant': 'InstanceBoundRead',
                             'id': 'CredentialEndpoint'},
                            {'edits': [{'count': 1,
                                        'new': 'IF role#"none" THEN',
                                        'old': 'IF role="trusted" THEN'}],
                             'expect_invariant': 'NoCredentials',
                             'id': 'UntrustedRole'},
                            {'edits': [{'count': 1,
                                        'new': 'Paths(role) == '
                                               '{"instance","alias","ip","region","signature"}',
                                        'old': 'Paths(role) == '
                                               '{"instance","alias","ip","region"}'}],
                             'expect_invariant': 'NoSignedDocument',
                             'id': 'SignedDocument'},
                            {'edits': [{'count': 1,
                                        'new': 's.now<s.expires',
                                        'old': 's.now<s.expires /\\ methodOK'}],
                             'expect_invariant': 'InstanceBoundRead',
                             'id': 'WrongReadMethod'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.request="none" /\\ TRUE /\\ ttlOK /\\ '
                                               '~forwarded /\\ randomOK',
                                        'old': '/\\ s.request="none" /\\ methodOK /\\ ttlOK /\\ '
                                               '~forwarded /\\ randomOK'}],
                             'expect_invariant': 'TokenAdmission',
                             'id': 'WrongTokenMethod'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.request="none" /\\ methodOK /\\ TRUE /\\ '
                                               '~forwarded /\\ randomOK',
                                        'old': '/\\ s.request="none" /\\ methodOK /\\ ttlOK /\\ '
                                               '~forwarded /\\ randomOK'}],
                             'expect_invariant': 'TokenAdmission',
                             'id': 'InvalidTTL'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.request="none" /\\ methodOK /\\ ttlOK /\\ '
                                               'TRUE /\\ randomOK',
                                        'old': '/\\ s.request="none" /\\ methodOK /\\ ttlOK /\\ '
                                               '~forwarded /\\ randomOK'}],
                             'expect_invariant': 'TokenAdmission',
                             'id': 'ForwardedToken'},
                            {'edits': [{'count': 1,
                                        'new': '/\\ s.request="none" /\\ methodOK /\\ ttlOK /\\ '
                                               '~forwarded /\\ TRUE',
                                        'old': '/\\ s.request="none" /\\ methodOK /\\ ttlOK /\\ '
                                               '~forwarded /\\ randomOK'}],
                             'expect_invariant': 'TokenAdmission',
                             'id': 'RandomFailure'},
                            {'edits': [{'count': 1,
                                        'new': 'Issue(methodOK,ttlOK,forwarded,randomOK,ttl) == '
                                               '/\\ TRUE',
                                        'old': 'Issue(methodOK,ttlOK,forwarded,randomOK,ttl) == '
                                               '/\\ ~s.closed'}],
                             'expect_invariant': 'TokenAdmission',
                             'id': 'IssueAfterClose'},
                            {'edits': [{'count': 1,
                                        'new': 'Read(token,methodOK,path,role) == /\\ TRUE',
                                        'old': 'Read(token,methodOK,path,role) == /\\ ~s.closed'}],
                             'expect_invariant': 'InstanceBoundRead',
                             'id': 'ReadAfterClose'},
                            {'edits': [{'count': 1,
                                        'new': '!.expires=s.now+ttl',
                                        'old': '!.expires=IF s.now+ttl<s.deadline THEN s.now+ttl '
                                               'ELSE s.deadline'}],
                             'expect_invariant': 'BoundedExpiry',
                             'id': 'UnboundedExpiry'}],
 'NativeCommandIssuer': [{'edits': [{'count': 1,
                                     'new': '/\\ s.lease=1 /\\ s.effects=0',
                                     'old': '/\\ ~s.sealed /\\ s.lease=1 /\\ s.effects=0'}],
                          'expect_invariant': 'CurrentOwnerFence',
                          'id': 'IgnoreOwnerSeal'},
                         {'edits': [{'count': 1,
                                     'new': '/\\ ~s.sealed /\\ s.effects=0',
                                     'old': '/\\ ~s.sealed /\\ s.lease=1 /\\ s.effects=0'}],
                          'expect_invariant': 'CurrentOwnerFence',
                          'id': 'IgnoreLeaseIncarnation'},
                         {'edits': [{'count': 1,
                                     'new': 'StartWorker == /\\ s.phase="worker" /\\ s.live',
                                     'old': 'StartWorker == /\\ s.phase="worker" /\\ s.live /\\ '
                                            '~s.restarted'}],
                          'expect_invariant': 'RestartNoWorker',
                          'id': 'OrphanWorkerRestart'},
                         {'edits': [{'count': 1,
                                     'new': 'IF s.reply \\in {"exit0","lost"} THEN "Success" ELSE '
                                            '"Unknown"',
                                     'old': 'IF s.reply="exit0" THEN "Success" ELSE "Unknown"'}],
                          'expect_invariant': 'KnownExitOnly',
                          'id': 'InventSuccessFromLostReply'},
                         {'edits': [{'count': 1,
                                     'new': 'IF s.reply \\in {"exit0","nonterminal"} THEN '
                                            '"Success" ELSE "Unknown"',
                                     'old': 'IF s.reply="exit0" THEN "Success" ELSE "Unknown"'}],
                          'expect_invariant': 'KnownExitOnly',
                          'id': 'InventSuccessFromPending'},
                         {'edits': [{'count': 1,
                                     'new': '!.doc=s.doc',
                                     'old': '!.doc=s.revision \\in {1,3}'}],
                          'expect_invariant': 'SinglePolicySnapshot',
                          'id': 'MixedPolicyRevisions'},
                         {'edits': [{'count': 1,
                                     'new': '!.reserved=FALSE, !.readback=FALSE',
                                     'old': '!.reserved=ok, !.readback=ok'},
                                    {'count': 1,
                                     'new': '/\\ ~s.worker',
                                     'old': '/\\ s.reserved /\\ s.readback /\\ ~s.worker'}],
                          'expect_invariant': 'WorkerRequiresReservation',
                          'id': 'ReserveAfterEffect'},
                         {'edits': [{'count': 1,
                                     'new': '/\\ s.phase \\in {"submit","reply"} /\\ s.live /\\ '
                                            '~s.restarted\n'
                                            ' /\\ s.parentIntent',
                                     'old': '/\\ s.phase="submit" /\\ s.live /\\ ~s.restarted\n'
                                            ' /\\ s.parentIntent'},
                                    {'count': 1,
                                     'new': '/\\ ~s.sealed /\\ s.lease=1 /\\ s.effects<2',
                                     'old': '/\\ ~s.sealed /\\ s.lease=1 /\\ s.effects=0'}],
                          'expect_invariant': 'AtMostOneEffect',
                          'id': 'DuplicateGuestEffect'},
                         {'edits': [{'count': 1, 'new': 'TRUE', 'old': 's.role=s.pageRole'}],
                          'expect_invariant': 'PageScope',
                          'id': 'PageRole'},
                         {'edits': [{'count': 1, 'new': 'TRUE', 'old': 's.region=s.pageRegion'}],
                          'expect_invariant': 'PageScope',
                          'id': 'PageRegion'},
                         {'edits': [{'count': 1, 'new': 'TRUE', 'old': 's.filter=s.pageFilter'}],
                          'expect_invariant': 'PageScope',
                          'id': 'PageFilter'},
                         {'edits': [{'count': 1, 'new': 'TRUE', 'old': 's.size=s.pageSize'}],
                          'expect_invariant': 'PageScope',
                          'id': 'PageSize'},
                         {'edits': [{'count': 1,
                                     'new': 's.unchangedRequest',
                                     'old': '~s.expired /\\ s.unchangedRequest'}],
                          'expect_invariant': 'PageScope',
                          'id': 'PageExpiry'},
                         {'edits': [{'count': 1,
                                     'new': '/\\ TRUE\n IN',
                                     'old': '/\\ s.unchangedRequest\n    IN'}],
                          'expect_invariant': 'PageRecordRevalidated',
                          'id': 'PageRetainedRequest'},
                         {'edits': [{'count': 1,
                                     'new': 'IF ok THEN s.items ELSE {}',
                                     'old': 'IF ok THEN s.frozen ELSE {}'}],
                          'expect_invariant': 'PageSnapshotImmutable',
                          'id': 'PageUsesLiveItems'}],
 'OwnedClockQualification': [{'edits': [{'count': 1,
                                         'new': 'admitted == TRUE /\\ ns /\\ fd /\\ platform',
                                         'old': 'admitted == owned /\\ ns /\\ fd /\\ platform'}],
                              'expect_invariant': 'OwnedProof',
                              'id': 'ArbitraryHTTPProof'},
                             {'edits': [{'count': 1,
                                         'new': 'admitted == owned /\\ TRUE /\\ fd /\\ platform',
                                         'old': 'admitted == owned /\\ ns /\\ fd /\\ platform'}],
                              'expect_invariant': 'OwnedProof',
                              'id': 'ForeignNamespace'},
                             {'edits': [{'count': 1,
                                         'new': 'admitted == owned /\\ ns /\\ TRUE /\\ platform',
                                         'old': 'admitted == owned /\\ ns /\\ fd /\\ platform'}],
                              'expect_invariant': 'OwnedProof',
                              'id': 'UncheckedInheritedFD'},
                             {'edits': [{'count': 1,
                                         'new': 'admitted == owned /\\ ns /\\ fd /\\ TRUE',
                                         'old': 'admitted == owned /\\ ns /\\ fd /\\ platform'}],
                              'expect_invariant': 'OwnedProof',
                              'id': 'UnsupportedPlatform'},
                             {'edits': [{'count': 1,
                                         'new': 'current == proof /\\ ~stopped',
                                         'old': 'current == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ pendingOwner=owner'}],
                              'expect_invariant': 'QualifiedOnlyCurrent',
                              'id': 'SampleWrongIncarnation'},
                             {'edits': [{'count': 1,
                                         'new': 'authenticated == TRUE /\\ nonce /\\ domain',
                                         'old': 'authenticated == mac /\\ nonce /\\ domain'}],
                              'expect_invariant': 'QualifiedOnlyCurrent',
                              'id': 'WrongSampleMAC'},
                             {'edits': [{'count': 1,
                                         'new': 'authenticated == mac /\\ TRUE /\\ domain',
                                         'old': 'authenticated == mac /\\ nonce /\\ domain'}],
                              'expect_invariant': 'QualifiedOnlyCurrent',
                              'id': 'ReplayedSampleNonce'},
                             {'edits': [{'count': 1,
                                         'new': 'authenticated == mac /\\ nonce /\\ TRUE',
                                         'old': 'authenticated == mac /\\ nonce /\\ domain'}],
                              'expect_invariant': 'QualifiedOnlyCurrent',
                              'id': 'ForeignSampleDomain'},
                             {'edits': [{'count': 1,
                                         'new': 'accepted == current /\\ authenticated /\\ now<4',
                                         'old': 'accepted == current /\\ authenticated /\\ bounds '
                                                '/\\ now<4'}],
                              'expect_invariant': 'QualifiedOnlyCurrent',
                              'id': 'UnboundedSample'},
                             {'edits': [{'count': 1,
                                         'new': 'accepted == current /\\ authenticated /\\ bounds',
                                         'old': 'accepted == current /\\ authenticated /\\ bounds '
                                                '/\\ now<4'}],
                              'expect_invariant': 'QualifiedOnlyCurrent',
                              'id': 'ExpiredSample'},
                             {'edits': [{'count': 1,
                                         'new': 'current == proof /\\ owner=proofOwner /\\ '
                                                'pendingOwner=owner',
                                         'old': 'current == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ pendingOwner=owner'}],
                              'expect_invariant': 'QualifiedOnlyCurrent',
                              'id': 'LateSampleAfterStop'},
                             {'edits': [{'count': 1,
                                         'new': 'accepted == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ TRUE /\\ nonce /\\ domain '
                                                '/\\ pathBodyStatus',
                                         'old': 'accepted == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ mac /\\ nonce /\\ domain /\\ '
                                                'pathBodyStatus'}],
                              'expect_invariant': 'AuthenticatedResponses',
                              'id': 'WrongResponseMAC'},
                             {'edits': [{'count': 1,
                                         'new': 'accepted == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ mac /\\ TRUE /\\ domain /\\ '
                                                'pathBodyStatus',
                                         'old': 'accepted == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ mac /\\ nonce /\\ domain /\\ '
                                                'pathBodyStatus'}],
                              'expect_invariant': 'AuthenticatedResponses',
                              'id': 'ReplayedResponseNonce'},
                             {'edits': [{'count': 1,
                                         'new': 'accepted == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ mac /\\ nonce /\\ TRUE /\\ '
                                                'pathBodyStatus',
                                         'old': 'accepted == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ mac /\\ nonce /\\ domain /\\ '
                                                'pathBodyStatus'}],
                              'expect_invariant': 'AuthenticatedResponses',
                              'id': 'ForeignResponseDomain'},
                             {'edits': [{'count': 1,
                                         'new': 'accepted == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ mac /\\ nonce /\\ domain /\\ '
                                                'TRUE',
                                         'old': 'accepted == proof /\\ ~stopped /\\ '
                                                'owner=proofOwner /\\ mac /\\ nonce /\\ domain /\\ '
                                                'pathBodyStatus'}],
                              'expect_invariant': 'AuthenticatedResponses',
                              'id': 'ChangedResponseRequest'},
                             {'edits': [{'count': 1,
                                         'new': "stopped'=TRUE /\\ qualified'=qualified",
                                         'old': "stopped'=TRUE /\\ qualified'=FALSE"}],
                              'expect_invariant': 'StopInvalidates',
                              'id': 'StopKeepsQualification'},
                             {'edits': [{'count': 1,
                                         'new': 'format == domain',
                                         'old': 'format == version=2 /\\ ticks /\\ domain'}],
                              'expect_invariant': 'V2Admission',
                              'id': 'V1WallAccepted'},
                             {'edits': [{'count': 1,
                                         'new': 'admitted == proof /\\ ~stopped /\\ live /\\ '
                                                'format /\\ now<3 /\\ converted>now',
                                         'old': 'admitted == current /\\ live /\\ format /\\ now<3 '
                                                '/\\ converted>now'}],
                              'expect_invariant': 'V2Admission',
                              'id': 'StartAfterOwnerRotation'},
                             {'edits': [{'count': 1,
                                         'new': 'live == TRUE',
                                         'old': 'live == qualified /\\ now<4'}],
                              'expect_invariant': 'V2Admission',
                              'id': 'UnqualifiedStart'},
                             {'edits': [{'count': 1,
                                         'new': 'absolute == now+3',
                                         'old': 'absolute == 3'}],
                              'expect_invariant': 'ConservativeOriginalDeadline',
                              'id': 'RenewAtReceipt'},
                             {'edits': [{'count': 1,
                                         'new': 'converted == absolute+1',
                                         'old': 'converted == absolute-1'}],
                              'expect_invariant': 'ConservativeOriginalDeadline',
                              'id': 'RoundDeadlineLater'},
                             {'edits': [{'count': 1,
                                         'new': 'readable == current /\\ retained /\\ now<4',
                                         'old': 'readable == current /\\ retained'}],
                              'expect_invariant': 'RetainedReadAfterExpiry',
                              'id': 'ExpiredReadBlocked'},
                             {'edits': [{'count': 1,
                                         'new': 'readable == proof /\\ owner=proofOwner /\\ '
                                                'retained',
                                         'old': 'readable == current /\\ retained'}],
                              'expect_invariant': 'ReadRequiresCurrentOwner',
                              'id': 'ReadAfterStop'},
                             {'edits': [{'count': 1,
                                         'new': 'readable == proof /\\ ~stopped /\\ retained',
                                         'old': 'readable == current /\\ retained'}],
                              'expect_invariant': 'ReadRequiresCurrentOwner',
                              'id': 'ReadAfterRotation'}],
 'ParticipantSessionLifecycle': [{'edits': [{'count': 1,
                                             'new': '~d.prepared /\\ private /\\ optin',
                                             'old': '~d.prepared /\\ pin /\\ private /\\ optin'}],
                                  'expect_invariant': 'PreparedEvidence',
                                  'id': 'MissingImagePin'},
                                 {'edits': [{'count': 1,
                                             'new': '~d.prepared /\\ pin /\\ optin',
                                             'old': '~d.prepared /\\ pin /\\ private /\\ optin'}],
                                  'expect_invariant': 'PreparedEvidence',
                                  'id': 'QGAFallback'},
                                 {'edits': [{'count': 1,
                                             'new': '~d.prepared /\\ pin /\\ private',
                                             'old': '~d.prepared /\\ pin /\\ private /\\ optin'}],
                                  'expect_invariant': 'PreparationOptIn',
                                  'id': 'ImplicitSessionOptIn'},
                                 {'edits': [{'count': 1,
                                             'new': 'd.artifact = "absent" /\\ absent',
                                             'old': 'd.artifact = "absent" /\\ valid /\\ absent'}],
                                  'expect_invariant': 'PackageEvidence',
                                  'id': 'UnverifiedOverlay'},
                                 {'edits': [{'count': 1,
                                             'new': 'd.artifact = "absent" /\\ valid',
                                             'old': 'd.artifact = "absent" /\\ valid /\\ absent'}],
                                  'expect_invariant': 'PackageEvidence',
                                  'id': 'OverwriteOverlay'},
                                 {'edits': [{'count': 1,
                                             'new': 'ClaimGuard(i) == IdentityOK(i) /\\ Current',
                                             'old': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current'}],
                                  'expect_invariant': 'ChannelTokenBinding',
                                  'id': 'StaleChannelToken'},
                                 {'edits': [{'count': 1,
                                             'new': 'd.handoff \\in {"fresh","expired"} /\\ '
                                                    'AdmitGuard(i)',
                                             'old': 'd.handoff = "fresh" /\\ AdmitGuard(i)'}],
                                  'expect_invariant': 'HandoffExpiry',
                                  'id': 'ExpiredHandoff'},
                                 {'edits': [{'count': 1,
                                             'new': 'IdentityOK(i) == i.credential',
                                             'old': 'IdentityOK(i) == i.participant /\\ '
                                                    'i.credential'}],
                                  'expect_invariant': 'BoundAdmission',
                                  'id': 'OperatorAdmission'},
                                 {'edits': [{'count': 1,
                                             'new': 'ClaimGuard(i) == i.participant /\\ i.role /\\ '
                                                    'i.target /\\ i.origin /\\ i.token /\\ Current',
                                             'old': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current'}],
                                  'expect_invariant': 'BoundAdmission',
                                  'id': 'CredentialRebind'},
                                 {'edits': [{'count': 1,
                                             'new': 'ClaimGuard(i) == i.participant /\\ '
                                                    'i.credential /\\ i.target /\\ i.origin /\\ '
                                                    'i.token /\\ Current',
                                             'old': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current'}],
                                  'expect_invariant': 'BoundAdmission',
                                  'id': 'RoleGenerationRebind'},
                                 {'edits': [{'count': 1,
                                             'new': 'ClaimGuard(i) == i.participant /\\ '
                                                    'i.credential /\\ i.role /\\ i.origin /\\ '
                                                    'i.token /\\ Current',
                                             'old': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current'}],
                                  'expect_invariant': 'BoundAdmission',
                                  'id': 'TargetRebind'},
                                 {'edits': [{'count': 1,
                                             'new': 'ClaimGuard(i) == i.participant /\\ '
                                                    'i.credential /\\ i.role /\\ i.target /\\ '
                                                    'i.token /\\ Current',
                                             'old': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current'}],
                                  'expect_invariant': 'BoundAdmission',
                                  'id': 'CrossOriginChannel'},
                                 {'edits': [{'count': 1,
                                             'new': 'AdmitGuard(i) == IdentityOK(i) /\\ ~d.closed',
                                             'old': 'AdmitGuard(i) == IdentityOK(i) /\\ Current '
                                                    '/\\ ~d.closed'}],
                                  'expect_invariant': 'CurrentAdmission',
                                  'id': 'RevokedAdmission'},
                                 {'edits': [{'count': 1,
                                             'new': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current /\\ d.token \\in {"fresh","used"}',
                                             'old': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current /\\ d.token = "fresh"'}],
                                  'expect_invariant': 'SingleUse',
                                  'id': 'ChannelReplay'},
                                 {'edits': [{'count': 1,
                                             'new': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current /\\ d.token \\in '
                                                    '{"fresh","expired"}',
                                             'old': 'ClaimGuard(i) == IdentityOK(i) /\\ i.token '
                                                    '/\\ Current /\\ d.token = "fresh"'}],
                                  'expect_invariant': 'SingleUse',
                                  'id': 'ExpiredChannel'},
                                 {'edits': [{'count': 1,
                                             'new': 'd.handoff = "used" /\\ TRUE',
                                             'old': 'd.handoff = "used" /\\ FALSE'}],
                                  'expect_invariant': 'SingleUse',
                                  'id': 'HandoffReplay'},
                                 {'edits': [{'count': 1,
                                             'new': '~d.hello /\\ TRUE',
                                             'old': '~d.hello /\\ matches'}],
                                  'expect_invariant': 'HelloEvidence',
                                  'id': 'WrongHello'},
                                 {'edits': [{'count': 1,
                                             'new': 'ReadyGuard == d.hello /\\ ~d.closed /\\ '
                                                    'Current',
                                             'old': 'ReadyGuard == d.hello /\\ d.live /\\ '
                                                    '~d.closed /\\ Current'}],
                                  'expect_invariant': 'ReadyEvidence',
                                  'id': 'ReadyAfterClose'},
                                 {'edits': [{'count': 1,
                                             'new': 'ReadGuard == ~d.closed /\\ d.live /\\ '
                                                    'd.channel',
                                             'old': 'ReadGuard == Current /\\ ~d.closed /\\ d.live '
                                                    '/\\ d.channel'}],
                                  'expect_invariant': 'NoPostRevokeOutput',
                                  'id': 'PublishAfterRevoke'},
                                 {'edits': [{'count': 1,
                                             'new': '!.driver = IF d.driver = 1 THEN 2 ELSE 1',
                                             'old': '!.driver = d.driver'}],
                                  'expect_invariant': 'ResumeKeepsDriver',
                                  'id': 'ResumeNewDriver'},
                                 {'edits': [{'count': 1,
                                             'new': 'ResumeGuard == d.phase \\in '
                                                    '{"resuming","closing"} /\\ d.live /\\ Current',
                                             'old': 'ResumeGuard == d.phase = "resuming" /\\ '
                                                    '~d.closed /\\ d.live /\\ Current'}],
                                  'expect_invariant': 'NoResurrection',
                                  'id': 'ResumeAfterShutdown'},
                                 {'edits': [{'count': 1,
                                             'new': 'ExitGuard == d.clean',
                                             'old': 'ExitGuard == d.drains = {"process", "input", '
                                                    '"output"} /\\ d.clean'}],
                                  'expect_invariant': 'GuestDrainEvidence',
                                  'id': 'ExitBeforeDrain'},
                                 {'edits': [{'count': 1,
                                             'new': 'ExitGuard == d.drains = {"process", "input", '
                                                    '"output"}',
                                             'old': 'ExitGuard == d.drains = {"process", "input", '
                                                    '"output"} /\\ d.clean'}],
                                  'expect_invariant': 'GuestDrainEvidence',
                                  'id': 'ExitOnUncertainClose'},
                                 {'edits': [{'count': 1,
                                             'new': 'TerminalGuard == d.exit /\\ d.clean',
                                             'old': 'TerminalGuard == d.exit /\\ d.joins /\\ '
                                                    'd.clean'}],
                                  'expect_invariant': 'TerminalEvidence',
                                  'id': 'TerminalBeforeJoin'},
                                 {'edits': [{'count': 1,
                                             'new': 'TerminalGuard == d.joins /\\ d.clean',
                                             'old': 'TerminalGuard == d.exit /\\ d.joins /\\ '
                                                    'd.clean'}],
                                  'expect_invariant': 'TerminalEvidence',
                                  'id': 'FabricatedExit'},
                                 {'edits': [{'count': 1,
                                             'new': 'FreshGuard == d.phase = "closing" /\\ '
                                                    '~d.closed',
                                             'old': 'FreshGuard == d.phase \\in '
                                                    '{"terminated","ended"} /\\ d.joins /\\ '
                                                    '~d.closed'}],
                                  'expect_invariant': 'FreshEvidence',
                                  'id': 'FreshBeforeJoin'},
                                 {'edits': [{'count': 1,
                                             'new': 'GreetingGuard == TRUE',
                                             'old': 'GreetingGuard == ~d.oldRelay'}],
                                  'expect_invariant': 'OneShell',
                                  'id': 'GreetingOfOldRelay'},
                                 {'edits': [{'count': 1,
                                             'new': 'GiveWayGuard == d.phase = "active"',
                                             'old': 'GiveWayGuard == d.phase = "active" /\\ '
                                                    '~(d.channel /\\ d.live)'}],
                                  'expect_invariant': 'UseKeepsInstance',
                                  'id': 'TakeInstanceInUse'}],
 'TerminalClientEpoch': [{'edits': [{'count': 1,
                                     'new': 'd.pending="receipt" /\\ TRUE',
                                     'old': 'd.pending="receipt" /\\ ReceiptCurrent'}],
                          'expect_invariant': 'ReceiptEvidence',
                          'id': 'LateNativeReceipt'},
                         {'edits': [{'count': 1,
                                     'new': '/\\ TRUE',
                                     'old': '/\\ d.opComponent=d.component /\\ d.opEpoch=d.epoch'}],
                          'expect_invariant': 'ReceiptEvidence',
                          'id': 'ReplacementReceipt'},
                         {'edits': [{'count': 1,
                                     'new': '/\\ d.socketComponent=d.component',
                                     'old': '/\\ d.socketComponent=d.component /\\ c'}],
                          'expect_invariant': 'SocketEvidence',
                          'id': 'StaleSocketCallback'},
                         {'edits': [{'count': 1,
                                     'new': '/\\ d.phase="connecting"',
                                     'old': '/\\ d.phase="connecting" /\\ d.opens=0'}],
                          'expect_invariant': 'SingleOpen',
                          'id': 'OpenTokenReplay'},
                         {'edits': [{'count': 1,
                                     'new': 'UICurrent == d.uiComponent=d.component',
                                     'old': 'UICurrent == d.mounted /\\ '
                                            'd.uiComponent=d.component'}],
                          'expect_invariant': 'UIEvidence',
                          'id': 'UnmountedUI'},
                         {'edits': [{'count': 1,
                                     'new': 'UICurrent == d.mounted',
                                     'old': 'UICurrent == d.mounted /\\ '
                                            'd.uiComponent=d.component'}],
                          'expect_invariant': 'UIEvidence',
                          'id': 'ReplacementUI'},
                         {'edits': [{'count': 1,
                                     'new': '!.channel=FALSE,!.phase="disconnected",!.remote="terminated"]\n'
                                            ' /\\ Record("dispose",TRUE)',
                                     'old': '!.channel=FALSE,!.phase="disconnected"]\n'
                                            ' /\\ Record("dispose",TRUE)'}],
                          'expect_invariant': 'DisposeNotRemoteTermination',
                          'id': 'DisposeFabricatesTermination'},
                         {'edits': [{'count': 1,
                                     'new': 'StartAllowed == ~d.disposed /\\ d.mounted',
                                     'old': 'StartAllowed == ~d.disposed /\\ d.mounted /\\ '
                                            '~d.started'}],
                          'expect_invariant': 'NoAutomaticStartRetry',
                          'id': 'AmbiguousStartRetry'},
                         {'edits': [{'count': 1,
                                     'new': '!.uiComponent=d.opComponent,!.known=FALSE,\n'
                                            '   !.phase=IF ReceiptCurrent',
                                     'old': '!.uiComponent=d.opComponent,\n'
                                            '   !.phase=IF ReceiptCurrent'}],
                          'expect_invariant': 'DiscardPreservesIdentity',
                          'id': 'DiscardClearsKnownSession'}]}

# Original Mac preparation/diagnostic projections; exact required scopes and controls.
BASE_MODELS.add('MacPreparationAdmission')
BASE_INVARIANTS['MacPreparationAdmission'] = {
    'TypeOK',
    'PlanEvidence',
    'ImageEvidence',
    'ImageHandle',
    'PlistEvidence',
    'OriginalBeforeCopy',
    'CopyEvidence',
    'CopySuccess',
    'PreparedEvidence',
    'InstalledEvidence',
    'FinalizedEvidence',
    'NoExecutionClaim',
}
REQUIRED_MUTANTS['MacPreparationAdmission'] = {
    'UnsupportedPlan',
    'ForeignGeneration',
    'UnsafePlanPaths',
    'AliasImage',
    'UnpinnedImage',
    'ExternalImage',
    'ChangedImage',
    'LostImageHandle',
    'UncheckedPlist',
    'UnpinnedOriginal',
    'UnobservedRemoval',
    'ReuseBuildDirectory',
    'UncheckedInstalledBinary',
    'UncleanBuild',
    'PlanStartsProcess',
    'CopyBeforeOriginalAdmission',
}
REQUIRED_SOURCE_SCOPES['MacPreparationAdmission'] = {
    'internal/workload/guesthvf/plan.go',
    'internal/workload/guesthvf/image_unix.go',
    'internal/workload/guesthvf/supervision.go',
    'tools/guesthvf-preflight/main.go',
    'tools/mac-hvf-probe/builder_plan.py',
}
BASE_MODELS.add('MacProbeLifecycle')
BASE_INVARIANTS['MacProbeLifecycle'] = {
    'TypeOK',
    'BuilderAttemptBeforeLaunch',
    'OwnedSuccessEvidence',
    'FailureCannotPass',
    'BuildReceiptAfterLog',
    'LaunchdSuccessEvidence',
    'AbsenceIsNotReap',
    'ReapClaimEvidence',
    'NoBattleQualification',
}
REQUIRED_MUTANTS['MacProbeLifecycle'] = {
    'LoseBuilderAttemptMarker',
    'PublishWithoutOwnedEvidence',
    'LaunchdFailureAsSuccess',
    'AbsenceAsReap',
    'PromoteDiagnosticToBattle',
    'IgnoreLogFailure',
    'ReportUnobservedServiceAbsence',
}
REQUIRED_SOURCE_SCOPES['MacProbeLifecycle'] = {
    'tools/mac-hvf-probe/probe.py',
    'tools/mac-hvf-probe/boot_probe.py',
    'tools/mac-hvf-probe/image_probe.py',
    'tools/mac-hvf-probe/builder_launch.py',
    'tools/mac-supervisor-test/launchd_owned_child.py',
    'tools/mac-hvf-probe/debian-seed/meta-data',
    'tools/mac-hvf-probe/debian-seed/network-config',
    'tools/mac-hvf-probe/debian-seed/user-data',
}


REQUIRED_SOURCE_SCOPES['CFNConditionAdmission'].add('internal/aws/cloudformation_validate.go')

BASE_MODELS.add('ECSTaskRevisionLifecycle')
BASE_INVARIANTS['ECSTaskRevisionLifecycle'] = {
    'CommitRequiresAdmission',
    'HistoryImmutable',
    'RevisionIdentity',
    'CleanupExact',
    'TypeOK',
}
REQUIRED_MUTANTS['ECSTaskRevisionLifecycle'] = {
    'UseStaleStackPlan',
    'PublishFailedStack',
    'OverwriteEarlierImage',
    'RetireRetainedRevision',
}
REQUIRED_SOURCE_SCOPES['ECSTaskRevisionLifecycle'] = {
    'internal/aws/catalog/ecs_revisions.go',
    'internal/aws/catalog/ecs_stack.go',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/ecs_task_definition_cloudformation.go',
    'internal/aws/cloudformation.go',
    'internal/aws/s3_cloudformation.go',
}

BASE_MODELS.add('VpcOriginReferenceLifecycle')
BASE_INVARIANTS['VpcOriginReferenceLifecycle'] = {
    'PrivateALBRequired',
    'RejectStaleMutation',
    'FailureRollsBack',
    'GenerationAdvances',
    'DeleteExact',
    'TypeOK',
}
REQUIRED_MUTANTS['VpcOriginReferenceLifecycle'] = {
    'AcceptPublicALB',
    'DeleteReferencedALB',
    'AcceptStaleUpdate',
    'DeleteDriftedStackOrigin',
    'CommitPartialOrigin',
}
REQUIRED_SOURCE_SCOPES['VpcOriginReferenceLifecycle'] = {
    'internal/aws/cloudfront_vpc_origin.go',
    'internal/aws/cloudfront_vpc_origin_http.go',
    'internal/aws/cloudformation_vpc_origin.go',
    'internal/aws/elb_store.go',
    'internal/aws/cloudformation.go',
    'internal/aws/s3.go',
    'internal/aws/s3_cloudformation.go',
    'internal/aws/ssm.go',
    'internal/server/server.go',
}

BASE_MODELS.add('CFNParameterRuleAdmission')
BASE_INVARIANTS['CFNParameterRuleAdmission'] = {
    'EveryOperandChecked',
    'ValidationIgnoresValues',
    'AllActiveAssertionsRequired',
    'PublicationFollowsAdmission',
    'ValidatedCreatesNothing',
    'TypeOK',
}
REQUIRED_MUTANTS['CFNParameterRuleAdmission'] = {
    'SkipInactiveShape',
    'IgnoreLateOperand',
    'ValidateWithValues',
    'AcceptEitherComparison',
    'IgnoreAdditionalAssertion',
    'EnforceInactiveRule',
    'PublishBeforeAdmission',
}
REQUIRED_SOURCE_SCOPES['CFNParameterRuleAdmission'] = {
    'internal/aws/cloudformation.go',
    'internal/aws/cloudformation_conditions.go',
    'internal/aws/cloudformation_rules.go',
    'internal/aws/cloudformation_validate.go',
}


BASE_MODELS.add('EC2VPCOwnership')
BASE_INVARIANTS['EC2VPCOwnership'] = {
    'NoAdoption',
    'FailureRollsBack',
    'NativeNeverDeletesStackVPC',
    'NativeDeleteExact',
    'NativeCreateOwned',
    'StackDeleteSparesNative',
    'QuotaBound',
    'DescribeExact',
    'TypeOK',
}
REQUIRED_MUTANTS['EC2VPCOwnership'] = {
    'SkipCreateAuthorization',
    'SkipDeleteAuthorization',
    'DeleteStackVPC',
    'DeleteOtherRegion',
    'OverwriteExistingVPC',
    'AdoptOtherOwnerVPC',
    'StackDeleteRemovesNative',
    'IgnoreNativeQuota',
    'MislabelStackVPC',
    'DescribeOtherRegion',
}
REQUIRED_SOURCE_SCOPES['EC2VPCOwnership'] = {
    'internal/aws/ec2_vpc.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_network.go',
    'internal/aws/ec2_network_cloudformation.go',
    'internal/aws/ssm.go',
    'internal/server/server.go',
}


BASE_MODELS.add('CloudDNSAtomicChange')
BASE_INVARIANTS['CloudDNSAtomicChange'] = {
    'TypeOK',
    'NoOrphanRecords',
    'AtomicPair',
    'ApexPreserved',
    'PendingInvisible',
    'DeniedStateUnchanged',
    'OnlyOwnerCommits',
    'ExactDeletionRequired',
    'CommittedStateMatchesIntent',
    'OtherProjectUnchanged',
    'HistoryPrefixPreserved',
    'ReceiptSequenceExact',
    'NonemptyDeletionRefused',
    'CleanupAdmissibleAtQuota',
}
REQUIRED_MUTANTS['CloudDNSAtomicChange'] = {
    'AcceptPreviousPairedState',
    'AcceptMissingNewestReceipt',
}
REQUIRED_SOURCE_SCOPES['CloudDNSAtomicChange'] = {
    'internal/gcp/dns/engine.go',
    'internal/gcp/dns/model.go',
    'internal/gcp/dns/operations.go',
    'internal/gcp/dns/pagination.go',
    'internal/gcp/dns/records.go',
    'internal/gcp/dns/store.go',
}

BASE_MODELS.add('CloudDNSChildToken')
BASE_INVARIANTS['CloudDNSChildToken'] = {
    'TypeOK',
    'NoOldGenerationReuse',
}
REQUIRED_MUTANTS['CloudDNSChildToken'] = {
    'AcceptOldGeneration',
}
REQUIRED_SOURCE_SCOPES['CloudDNSChildToken'] = {
    'internal/gcp/dns/engine.go',
    'internal/gcp/dns/model.go',
    'internal/gcp/dns/operations.go',
    'internal/gcp/dns/pagination.go',
}


BASE_MODELS.add('CloudDNSConsoleScope')
BASE_INVARIANTS['CloudDNSConsoleScope'] = {
    'TypeOK',
    'CapabilityAuthorized',
    'OnlyCurrentDiscovery',
    'OnlyCurrentReadVisible',
    'NoStaleContinuation',
}
REQUIRED_MUTANTS['CloudDNSConsoleScope'] = {
    'AllowUntrusted',
    'AllowHandoff',
    'AllowNonOwner',
    'ReuseSamePrincipal',
    'ExposeStaleRead',
    'ContinueStaleRead',
}
REQUIRED_SOURCE_SCOPES['CloudDNSConsoleScope'] = {
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/gcp-console-shell.jsx',
    'tools/console/src/gcp-dns-requests.mjs',
    'tools/console/src/gcp-dns.jsx',
    'tools/console/src/main.jsx',
}
BASE_MODELS.add('AzureConditionalCRCRead')
BASE_INVARIANTS['AzureConditionalCRCRead'] = {
    'TypeOK',
    'DeniedBeforeOptions',
    'OptionsBeforeLookup',
    'MissingBeforeDate',
    'CacheHitHasNoPartialOutput',
    'EligibleSelectedCRC',
    'CRCRejectsOversize',
    'CRCEmitsOnlyWhenRequested',
}
REQUIRED_MUTANTS['AzureConditionalCRCRead'] = {
    'OptionsBeforeOwner',
    'LookupBeforeOptions',
    'CacheBeforeExistence',
    'EmitCRCOnCacheHit',
    'OmitCap',
}
REQUIRED_SOURCE_SCOPES['AzureConditionalCRCRead'] = {
    'internal/azure/blob/http.go',
    'internal/azure/blob/range.go',
    'internal/azure/blob/store.go',
    'internal/azure/blob/types.go',
    'internal/azure/blob/range_crc64_test.go',
    'internal/azure/blob/read_time_condition_test.go',
    'internal/azure/blob/read_time_range_checksum_test.go',
}


BASE_MODELS.add('AzureStructuredReadAdmission')
BASE_INVARIANTS['AzureStructuredReadAdmission'] = {'FullHasNoRangeMetadata', 'LargeReadsAreQuiet', 'RangeHasRangeMetadata', 'LegacyIsUnchanged', 'DeniedOrConditionalIsQuiet', 'TypeOK', 'ExactNegotiation'}
REQUIRED_MUTANTS['AzureStructuredReadAdmission'] = {'IgnoreMarker', 'AllowNonGet', 'FrameOnNotModified', 'SkipSizeCap', 'WholeHasStoredMD5', 'LegacyIntoXSM', 'RangeLosesStoredMD5', 'AllowConflict', 'WidenVersion'}
REQUIRED_SOURCE_SCOPES['AzureStructuredReadAdmission'] = {'internal/azure/blob/structured_crc64.go', 'internal/azure/blob/http.go'}
AZURE_STRUCTURED_READ_MUTATIONS = [{'id': 'WidenVersion', 'edits': [{'old': 'VersionOK(q) == q.version="XSM"', 'new': 'VersionOK(q) == q.version#"Legacy"', 'count': 1}], 'expect_invariant': 'ExactNegotiation'}, {'id': 'IgnoreMarker', 'edits': [{'old': 'MarkerOK(q) == q.marker="CRC"', 'new': 'MarkerOK(q) == TRUE', 'count': 1}], 'expect_invariant': 'ExactNegotiation'}, {'id': 'AllowNonGet', 'edits': [{'old': 'OperationOK(q) == q.operation="GetBlob"', 'new': 'OperationOK(q) == TRUE', 'count': 1}], 'expect_invariant': 'ExactNegotiation'}, {'id': 'AllowConflict', 'edits': [{'old': 'TransportOK(q) == ~q.plainChecksum', 'new': 'TransportOK(q) == TRUE', 'count': 1}], 'expect_invariant': 'ExactNegotiation'}, {'id': 'LegacyIntoXSM', 'edits': [{'old': 'THEN IF q.marker="None" THEN Reply("Legacy","Legacy",FALSE,FALSE,FALSE) ELSE Quiet("400")', 'new': 'THEN IF q.marker="None" THEN Structured(q) ELSE Quiet("400")', 'count': 1}], 'expect_invariant': 'LegacyIsUnchanged'}, {'id': 'FrameOnNotModified', 'edits': [{'old': '[] OTHER -> Quiet(status)', 'new': '[] OTHER -> IF status="304" THEN Reply(status,"FullXSM",TRUE,FALSE,FALSE) ELSE Quiet(status)', 'count': 1}], 'expect_invariant': 'DeniedOrConditionalIsQuiet'}, {'id': 'SkipSizeCap', 'edits': [{'old': 'q.nativeRead \\in {"LargeWhole","LargeRange"} -> "400"', 'new': 'q.nativeRead \\in {"LargeWhole","LargeRange"} -> "200"', 'count': 1}], 'expect_invariant': 'LargeReadsAreQuiet'}, {'id': 'WholeHasStoredMD5', 'edits': [{'old': 'status="200" -> Reply(status,"FullXSM",TRUE,FALSE,FALSE)', 'new': 'status="200" -> Reply(status,"FullXSM",TRUE,FALSE,TRUE)', 'count': 1}], 'expect_invariant': 'FullHasNoRangeMetadata'}, {'id': 'RangeLosesStoredMD5', 'edits': [{'old': 'status="206" -> Reply(status,"RangedXSM",TRUE,TRUE,TRUE)', 'new': 'status="206" -> Reply(status,"RangedXSM",TRUE,TRUE,FALSE)', 'count': 1}], 'expect_invariant': 'RangeHasRangeMetadata'}]


BASE_MODELS.add('AzureBlobRowDownload')
BASE_INVARIANTS['AzureBlobRowDownload'] = set(['TypeOK', 'RowIsRequestTarget', 'CurrentDownloadOnly', 'SuccessfulBytesOnly'])
REQUIRED_SOURCE_SCOPES['AzureBlobRowDownload'] = set(['internal/server/web/app.js', 'tools/console/src/azure-blob.jsx'])
AZURE_BLOB_ROW_DOWNLOAD_CONTROLS = [{'id': 'UseToolbarSelection',
  'edits': [{'old': 'RequestTarget(row) == row',
             'new': 'RequestTarget(row) == selected',
             'count': 1}],
  'expect_invariant': 'RowIsRequestTarget'},
 {'id': 'AllowRetiredCompletion',
  'edits': [{'old': 'StillCurrent == active /\\ pending.epoch = epoch',
             'new': 'StillCurrent == TRUE',
             'count': 1}],
  'expect_invariant': 'CurrentDownloadOnly'},
 {'id': 'AllowBadPayload',
  'edits': [{'old': 'HasBytes(result) == result = "ok"',
             'new': 'HasBytes(result) == TRUE',
             'count': 1}],
  'expect_invariant': 'SuccessfulBytesOnly'}]
REQUIRED_MUTANTS['AzureBlobRowDownload'] = {m['id'] for m in AZURE_BLOB_ROW_DOWNLOAD_CONTROLS}

BASE_MODELS.add('SakuraServerMetadata')
BASE_INVARIANTS['SakuraServerMetadata'] = {
    'TypeOK',
    'FrozenScope',
    'OnlyOwnerRealmLookup',
    'ReopenBinding',
    'FailureFrame',
    'PeerFrame',
    'ReadAndReopenSnapshot',
    'FreshCommittedID',
    'AllocatorOnlyCreate',
    'CommitExact',
    'StoredIDsAndQuota',
}
REQUIRED_MUTANTS['SakuraServerMetadata'] = {
    'AcceptWrongServerRealm',
    'ReuseDeletedServerID',
}
REQUIRED_SOURCE_SCOPES['SakuraServerMetadata'] = {
    'rust/crates/core/src/schema.rs',
    'internal/sakura/iaas/attachments.go',
    'internal/sakura/iaas/find.go',
    'internal/sakura/iaas/resource_http.go',
    'internal/sakura/iaas/resource_kinds.go',
    'internal/sakura/iaas/resource_store.go',
    'internal/sakura/iaas/resource_view.go',
    'internal/sakura/iaas/server_http.go',
    'internal/sakura/iaas/server_store.go',
}

BASE_MODELS.add('SakuraServerReadEpoch')
BASE_INVARIANTS['SakuraServerReadEpoch'] = {
    'TypeOK',
    'NoUnadvertisedMount',
    'OnlyCurrentResult',
    'NoDifferentServer',
}
REQUIRED_MUTANTS['SakuraServerReadEpoch'] = {
    'IgnoreDisabled',
    'IgnoreMalformed',
    'IgnoreHandoff',
    'IgnoreContext',
    'IgnoreRevision',
    'AcceptWrongServer',
}
REQUIRED_SOURCE_SCOPES['SakuraServerReadEpoch'] = {
    'internal/server/sakura_provider.go',
    'internal/server/web/app.js',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/main.jsx',
    'tools/console/src/sakura-console.jsx',
    'tools/console/src/sakura-server-read.mjs',
    'tools/console/src/sakura-servers.jsx',
}
SAKURA_SERVER_READ_EPOCH_MUTATIONS = [{'id': 'IgnoreDisabled', 'edits': [{'old': 'config.enabled /\\ config.valid /\\ ~config.handoff', 'new': 'config.valid /\\ ~config.handoff', 'count': 1}], 'expect_invariant': 'NoUnadvertisedMount'}, {'id': 'IgnoreMalformed', 'edits': [{'old': 'config.enabled /\\ config.valid /\\ ~config.handoff', 'new': 'config.enabled /\\ ~config.handoff', 'count': 1}], 'expect_invariant': 'NoUnadvertisedMount'}, {'id': 'IgnoreHandoff', 'edits': [{'old': 'config.enabled /\\ config.valid /\\ ~config.handoff', 'new': 'config.enabled /\\ config.valid', 'count': 1}], 'expect_invariant': 'NoUnadvertisedMount'}, {'id': 'IgnoreContext', 'edits': [{'old': 'BoundContext(r) == r.context = context.sequence', 'new': 'BoundContext(r) == TRUE', 'count': 1}], 'expect_invariant': 'OnlyCurrentResult'}, {'id': 'IgnoreRevision', 'edits': [{'old': 'BoundRevision(r) == r.revision = revision', 'new': 'BoundRevision(r) == TRUE', 'count': 1}], 'expect_invariant': 'OnlyCurrentResult'}, {'id': 'AcceptWrongServer', 'edits': [{'old': 'ProjectionOK(r, actual) == r.target = actual', 'new': 'ProjectionOK(r, actual) == TRUE', 'count': 1}], 'expect_invariant': 'NoDifferentServer'}]

BASE_MODELS.add('SimpleDBLifecycle')
BASE_INVARIANTS['SimpleDBLifecycle'] = {
    'TypeOK',
    'NoOrphans',
    'PendingInvisible',
    'RefusalUnchanged',
    'AuthorizedCommit',
    'PeerFrame',
    'CommittedExact',
    'DurableAck',
    'RestartExact',
    'DeleteEmpty',
    'CreateIdempotent',
    'PutSetExact',
}
REQUIRED_MUTANTS['SimpleDBLifecycle'] = {
    'PublishStagedSimpleDB',
    'LoseExistingSimpleDBValuesOnAppend',
}
REQUIRED_SOURCE_SCOPES['SimpleDBLifecycle'] = {
    'internal/aws/simpledb/store.go',
    'internal/aws/simpledb/domain.go',
    'internal/aws/simpledb/item.go',
}

BASE_MODELS.add('SimpleDBPageCursor')
BASE_INVARIANTS['SimpleDBPageCursor'] = {
    'TypeOK',
    'CursorBinding',
    'ExactPage',
    'ReadOnly',
}
REQUIRED_MUTANTS['SimpleDBPageCursor'] = {
    'IncludeAnchor',
    'AcceptPreviousEpoch',
}
REQUIRED_SOURCE_SCOPES['SimpleDBPageCursor'] = {
    'internal/aws/simpledb/pagination.go',
    'internal/aws/simpledb/store.go',
}

BASE_MODELS.add('SimpleDBQueryAdmission')
BASE_INVARIANTS['SimpleDBQueryAdmission'] = {
    'TypeOK',
    'OneDispatch',
    'MalformedNeverDispatches',
    'TrustedAdmissionBeforeDispatch',
    'ConfiguredScopeBinding',
    'EnvelopeMatchesOutcome',
}
REQUIRED_MUTANTS['SimpleDBQueryAdmission'] = {
    'SkipTypedDomainGuard',
    'SelectPeerScope',
}
REQUIRED_SOURCE_SCOPES['SimpleDBQueryAdmission'] = {
    'internal/aws/simpledb/validation.go',
    'internal/aws/simpledb/http.go',
    'internal/aws/simpledb_gateway.go',
}


# Cognito local pool metadata only: immutable bounds and independent controls.
COGNITO_METADATA_BOUNDS = 'Four consecutive actions including at most one restart; two signed-region labels, one runtime account and a peer-store fixture, three ordered ID suffixes, local capacity two, MaxResults 1/2/60 and invalid boundary values, one retained cursor, independent credential/exercise/region/account/integrity/page-size/restart challenges.'
COGNITO_METADATA_CONFIG = 'INIT Init\nNEXT Next\nCONSTANTS\n  StepLimit = 4\n  Capacity = 2\n  None = noValue\nINVARIANTS TypeOK AdmissionBeforeStorage ScopedCRUD ExactOrderedPage ExactNextToken RestartPersistsRows\nCHECK_DEADLOCK FALSE\n'
BASE_MODELS.add('CognitoParticipantConsole')
BASE_INVARIANTS['CognitoParticipantConsole'] = {
    'IdentityView',
    'HeldGrant',
    'CurrentScope',
    'CommandCounts',
    'ReportedOutcome',
}
REQUIRED_MUTANTS['CognitoParticipantConsole'] = {
    'TreatSignUpAsVerified',
    'PublishOnIssue',
    'ReusePriorAccessOnRenew',
    'ExposeDeniedCredential',
    'PublishWrongGetUser',
    'KeepMismatchedCredential',
    'SendAfterRetiredDecode',
    'ReplacePendingIntent',
    'ResendLostCommand',
    'AcknowledgeLostRevocation',
    'ForgetUncommittedLiveFamily',
    'RestoreCommittedRevocation',
    'PermitUnknownWrite',
    'AttributeRecoveryToLostWrite',
    'AutomaticallyVerifyScalarGrant',
    'OmitConsoleRevocationCheck',
    'VerifyScalarRevocationFromAck',
    'ReissueAfterVerificationError',
    'RetainGrantAfterDiscard',
    'PublishRetiredRead',
    'RetainRetiredIssuedHandle',
    'AcceptGrantForSignup',
    'UnlockUnverifiedIssuance',
    'KeepVerifiedAfterCurrentRefusal',
    'PreserveRetiredScope',
    'FabricateHandleAfterLostLogin',
    'SubstituteOldScalarReadHandle',
    'SubstituteOldConsoleReadHandle',
    'AcceptFormerIssueDuringNewCommand',
    'PublishFormerReadDuringNewRead',
    'EnterMissingSurface',
    'SubmitAfterScopeDiscoveryChanged',
    'SendAfterDiscoveryFailure',
    'RetainOldScopeOnRemount',
}
REQUIRED_SOURCE_SCOPES['CognitoParticipantConsole'] = {
    'internal/server/cognito_user_pools_capabilities.go',
    'internal/server/server.go',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/console-home.jsx',
    'internal/server/apidocs/cognito-password.html',
    'tools/console/src/cognito-password.jsx',
    'tools/console/src/cognito-password.mjs',
    'tools/console/src/main.jsx',
    'internal/server/apidocs/cognito-password-init.js',
    'internal/server/web/app.js',
}

BASE_MODELS.add('CognitoPasswordFamilies')
BASE_INVARIANTS['CognitoPasswordFamilies'] = {
    'Reply',
    'Publication',
    'Frame',
    'Abort',
    'Commit',
}
REQUIRED_MUTANTS['CognitoPasswordFamilies'] = {
    'AcceptForeignTeamLogin',
    'ConfirmWithoutSignedRequest',
    'AllowConfirmationWithoutPoolRight',
    'IssueBeforeConfirmation',
    'IgnorePasswordVerifier',
    'UseFederationOnlyClient',
    'UseUnrelatedPublicClient',
    'RenewUnderWrongClient',
    'RevokeWithUnrelatedClient',
    'ReadForeignTeamSignedAccess',
    'AcceptIdTokenAtGet',
    'IgnoreApiAccessScope',
    'AcceptIdSigningKeyForAccess',
    'AcceptAccessKeyForOfflineId',
    'UseSharedPurposeKey',
    'RefreshAfterRevocation',
    'OnlineAfterFamilyRevoked',
    'OnlineRefreshedDescendantAfterRevoke',
    'RevokeAllFamilies',
    'EraseFamilyRevocationOnRestart',
    'InvalidateOfflineSignatureOnRevoke',
    'ExtendAccessAtExpiryEquality',
    'ExtendRefreshAtExpiryEquality',
    'UseFirstLoginDeadlineForSecond',
    'RefreshRaisesFamilyExpiry',
    'PublishRefreshUnderDifferentOrigin',
    'PublishTokenAfterFailedCommit',
    'ReturnCredentialAfterLostReply',
    'KeepIssueAfterFailure',
    'KeepRevokeAfterFailure',
    'KeepIssueAfterCancel',
    'KeepRevokeAfterCancel',
    'KeepIssueAfterDeadline',
    'KeepRevokeAfterDeadline',
    'DiscardFamilyOnLostIssue',
    'DiscardCommitOnLostRevoke',
    'ExposePhysicalRowDuringStage',
    'ChangePeerOnOwnerRevoke',
    'RefreshSecretSubstitutesForAccess',
    'UseAdminSignatureAsUserLogin',
    'CutActiveAccessAtRefreshDeadline',
    'AcceptTokenOnReplacementPool',
    'AcceptTokenOnReplacementClient',
    'AcceptTokenOnReplacementSubject',
    'ExposeStagedLogin',
    'ExposeStagedRevoke',
    'RebindRetiredRefreshToRecreatedOwner',
    'HonorOtherTeamRefreshDigest',
}
REQUIRED_SOURCE_SCOPES['CognitoPasswordFamilies'] = {
    'internal/aws/cognito_user_pools.go',
    'internal/aws/cognitoidp/http.go',
    'internal/aws/cognitoidp/pools.go',
    'internal/aws/cognitoidp/directory_store.go',
    'internal/aws/cognitoidp/password_clients.go',
    'internal/aws/cognitoidp/password_public.go',
    'internal/aws/cognitoidp/password_tokens.go',
    'internal/server/server.go',
}

BASE_MODELS.add('CognitoDirectoryMembership')
BASE_INVARIANTS['CognitoDirectoryMembership'] = {
    'Reply',
    'ReadViews',
    'NoOrphan',
    'Frame',
    'ReservedSubjects',
    'InFlight',
}
REQUIRED_MUTANTS['CognitoDirectoryMembership'] = {
    'AcceptWrongPoolForCreate',
    'AcceptWrongPoolForGet',
    'AcceptWrongPoolForDelete',
    'AcceptWrongPoolForAdd',
    'AcceptWrongPoolForRemove',
    'AcceptWrongPoolForByUser',
    'AcceptWrongPoolForByGroup',
    'ReuseDeletedSubjectAsLogin',
    'ScopeReservedSubjectToNewName',
    'RefuseUnissuedUUIDName',
    'RefuseLegitimateIAMWildcard',
    'IgnoreExplicitDeny',
    'UseReadGrantForMembershipRemoval',
    'ForgetIssuedSubject',
    'EraseRetiredSubject',
    'ReissueFormerSubject',
    'AllowStalePhysicalSelector',
    'ListMissingUserAsEmpty',
    'ListMissingGroupAsEmpty',
    'AdmitThirdDistinctGroup',
    'ChargeRepeatedAddAtCapacity',
    'CountOtherUsersMemberships',
    'RetainRemovedEdge',
    'AddWrongMembership',
    'RetainDeletedUserMemberships',
    'RetainDeletedGroupMemberships',
    'DeleteOtherOwnersEdges',
    'AdoptMembershipForNewSubject',
    'AdoptMembershipForNewGroup',
    'ProjectOtherUsersGroups',
    'ProjectUsersFromDifferentGroups',
    'AcceptCursorForDifferentPool',
    'AcceptCursorForDifferentActor',
    'AcceptCursorForDifferentOperation',
    'AcceptCursorForDifferentSelector',
    'AcceptCursorForChangedPageSize',
    'AcceptCursorForPreviousProcess',
    'AcceptCursorForRecreatedEndpoint',
    'IgnoreContinuationKeyset',
    'SkipFirstMembership',
    'ReturnCursorAtEnd',
    'LeakDataForLimitZero',
    'DropMembershipsOnReopen',
    'PublishDespiteCancel',
    'PublishDespiteDeadline',
    'PublishDespiteFailed',
    'DiscardLostCreate',
    'DiscardLostDelete',
    'DiscardLostAdd',
    'DiscardLostRemove',
    'ExposePartiallyStagedWrite',
}
REQUIRED_SOURCE_SCOPES['CognitoDirectoryMembership'] = {
    'internal/aws/cognitoidp/directory_http.go',
    'internal/aws/cognitoidp/directory_store.go',
    'internal/aws/cognitoidp/membership_page.go',
    'internal/aws/cognitoidp/groups.go',
    'internal/aws/cognitoidp/groups_pagination.go',
    'internal/aws/cognitoidp/http.go',
    'internal/aws/cognitoidp/pools.go',
}

BASE_MODELS.add('CognitoPoolGroupLifecycle')
BASE_INVARIANTS['CognitoPoolGroupLifecycle'] = {
    'ExpectedReply',
    'ExpectedValue',
    'ExpectedPage',
    'Frame',
    'InFlight',
}
REQUIRED_MUTANTS['CognitoPoolGroupLifecycle'] = {
    'AuthorizeForeignPoolForCreate',
    'AuthorizeForeignPoolForGet',
    'AuthorizeForeignPoolForUpdate',
    'AuthorizeForeignPoolForDelete',
    'AuthorizeForeignPoolForList',
    'UseGetGrantForContinuation',
    'AcceptRetiredPhysicalParent',
    'PermitDuplicate',
    'AdmitThirdDistinctName',
    'ChargePeerGroupToOwner',
    'DropEmptyDescription',
    'TreatZeroAsAbsent',
    'ErasePrecedenceOnPatch',
    'ReplaceCreationOnUpdate',
    'FreezeModifiedOnUpdate',
    'RetainRemovedGroup',
    'CascadeAcrossPoolBoundary',
    'RetainChildOfRemovedPool',
    'CopyOldGroupsIntoNewPool',
    'DropPeerOnRestart',
    'ReuseCursorAfterRestart',
    'AllowCursorFromPeerTeam',
    'AllowCursorFromOtherPool',
    'AcceptCursorUnderRecreatedPool',
    'PermitDifferentCursorActor',
    'PermitChangedCursorSize',
    'ResumeFromFirstName',
    'RequireAnchorRowToStayLive',
    'ReturnCursorAtEnd',
    'ReturnANameForLimitZero',
    'PageFromOtherParent',
    'CommitDespiteCancel',
    'CommitDespiteDeadline',
    'CommitDespiteFailed',
    'DiscardCommittedCreateAfterLostResponse',
    'DiscardCommittedUpdateAfterLostResponse',
    'DiscardCommittedDeleteAfterLostResponse',
    'LeakRowOnLostResponse',
    'ExposeStagedWrite',
}
REQUIRED_SOURCE_SCOPES['CognitoPoolGroupLifecycle'] = {
    'internal/aws/cognitoidp/groups.go',
    'internal/aws/cognitoidp/groups_http.go',
    'internal/aws/cognitoidp/groups_pagination.go',
    'internal/aws/cognitoidp/pools.go',
    'internal/aws/cognitoidp/pagination.go',
}

BASE_MODELS.add('CognitoUserPoolMetadata')
BASE_INVARIANTS['CognitoUserPoolMetadata'] = {
    'TypeOK', 'AdmissionBeforeStorage', 'ScopedCRUD', 'ExactOrderedPage', 'ExactNextToken',
    'RestartPersistsRows',
}
REQUIRED_MUTANTS['CognitoUserPoolMetadata'] = {
    'AcceptUnsignedLocal', 'AcceptDummySigning', 'AcceptBrowserCredential', 'AcceptOtherSigningService',
    'IgnoreCredentialPrincipal', 'AcceptUnboundHeaders', 'AdmitUnsupportedOperation',
    'AllowUnsupportedInput', 'ExpandPageSizeRange', 'ApproveWildcardItem', 'IgnoreRequestedAction',
    'TrustCursorForAuthorization', 'DecodeBeforeAuthorization', 'IgnoreCursorIntegrity',
    'IgnoreCursorMarkerShape', 'AcceptRetiredStoreCursor', 'IgnoreCursorAccount', 'IgnoreCursorRegion',
    'IgnoreCursorCredential', 'IgnoreCursorExercise', 'IgnoreCursorPageSize', 'ExpireDeletedMarker',
    'IgnorePoolCapacity', 'AcceptCreateCollision', 'ReadOrDeletePeerAccount', 'ReadOrDeletePeerRegion',
    'ListPeerAccount', 'ListPeerRegion', 'ReplayCursorMarker', 'DropRemainingPage',
    'InventTerminalCursor', 'SkipAfterCursor', 'LosePersistedRows',
}
REQUIRED_SOURCE_SCOPES['CognitoUserPoolMetadata'] = {
    'internal/aws/cognito_user_pools.go', 'internal/aws/cognitoidp/http.go',
    'internal/aws/cognitoidp/pagination.go', 'internal/aws/cognitoidp/pools.go', 'internal/aws/s3.go',
    'internal/aws/ssm.go', 'internal/aws/sts_signature.go', 'internal/server/access_sdk.go',
    'internal/server/cognito_user_pools_capabilities.go', 'internal/server/server.go',
    'rust/crates/cognito/src/lib.rs',
}


BASE_MODELS.add('CognitoFederationPoolOwnership')
BASE_INVARIANTS['CognitoFederationPoolOwnership'] = {'TypeOK', 'PeerFrame', 'CanonicalTransition'}
REQUIRED_SOURCE_SCOPES['CognitoFederationPoolOwnership'] = {
    'internal/aws/cognitoidp/federation_store.go', 'internal/aws/cognitoidp/pools.go',
}
REQUIRED_MUTANTS['CognitoFederationPoolOwnership'] = {
    'WritePeerAccount', 'WritePeerRegion', 'WriteSiblingPool', 'IgnoreRevision', 'WriteUnopenedPool',
    'RetainOnDelete', 'WriteAbsentPool', 'ReuseRetiredRevision', 'IgnoreFailedCommit',
}

BASE_MODELS.add('CognitoFederationConfiguration')
BASE_INVARIANTS['CognitoFederationConfiguration'] = {'TypeOK', 'NoDanglingClient', 'AuthorityFrame', 'ExactBinding', 'MutationFrame'}
REQUIRED_SOURCE_SCOPES['CognitoFederationConfiguration'] = {
    'internal/aws/cognitoidp/federation_config.go', 'internal/aws/cognitoidp/federation_metadata.go',
    'internal/aws/cognitoidp/federation_publisher.go', 'internal/aws/cognitoidp/federation_store.go',
    'internal/aws/cognitoidp/pools.go',
}
REQUIRED_MUTANTS['CognitoFederationConfiguration'] = {
    'DefaultAdmission', 'AllowOtherPoolGrant', 'AllowWrongAction', 'OneDescribeSuffices',
    'UseExpiredSource', 'AcceptPlain', 'UseUnregisteredCallback', 'IgnoreStaleRevision',
    'IgnoreClientProvider', 'UseExpiredBinding', 'AllowUnsupportedScope', 'DeleteReferencedProvider',
    'ClientWithoutProvider', 'PeerWrite', 'KeepRevision', 'DropAuthorizedWrite',
}

BASE_MODELS.add('CognitoFederationNativeAdmission')
BASE_INVARIANTS['CognitoFederationNativeAdmission'] = {
    'TypeOK', 'ExactNativeAdmission', 'ProviderListRefusal', 'NativeProjection', 'CanonicalFrame',
    'DormantCommit', 'UpdateCommit', 'ExactClientView', 'ExactResaveOutcome', 'ExactResaveView',
    'HostedCaptureGate', 'HostedRevisionFence',
}
REQUIRED_SOURCE_SCOPES['CognitoFederationNativeAdmission'] = {
    'cmd/simulator/main.go', 'internal/aws/cognitoidp/federation_http.go',
    'internal/aws/cognitoidp/federation_config.go',
    'internal/aws/cognitoidp/federation_provider_resave.go',
    'internal/aws/cognitoidp/federation_publisher.go', 'internal/aws/cognitoidp/federation_store.go',
    'internal/aws/cognitoidp/hosted_managed_login.go',
    'internal/aws/cognitoidp/hosted_browser.go', 'internal/aws/cognitoidp/hosted_state.go', 'internal/aws/cognitoidp/http.go',
    'internal/aws/cognitoidp/pools.go', 'internal/server/cognito_user_pools_capabilities.go',
    'internal/server/sakura_provider.go', 'internal/server/server.go',
}
REQUIRED_MUTANTS['CognitoFederationNativeAdmission'] = {
    'ForceOn', 'UseUnverified', 'AcceptOtherPeer', 'AcceptBrowserHeaders', 'IgnoreScope',
    'IgnoreShape', 'AllowWrongGrant', 'EnableLoginDispatch', 'ReturnRawGraph', 'SkipPoolLookup',
    'IgnoreProviderReference', 'WritePeerRegion', 'WrongProjection',
    'DisableNativeClientUpdate', 'AllowPartialUpdateProfile', 'AcceptUnsupportedUpdateProfile',
    'AcceptUnknownUpdateClient', 'SkipRegisteredUpdateProvider', 'SkipCurrentUpdatePin',
    'AcknowledgeRejectedUpdate', 'PublishUncommittedBinding', 'RewriteSiblingClient',
    'KeepPreviousClientRevision', 'ReadPreviousClientBinding', 'IgnoreHostedRevision', 'RetagPendingUpdate',
    'AcceptOmittedCreateProviderList', 'AcceptNullCreateProviderList', 'MislabelCreateProviderListRefusal',
    'AcceptEmptyUpdateProviderList', 'AcceptOmittedUpdateProviderList', 'AcceptNullUpdateProviderList',
    'RejectDormantWithoutProvider', 'AcknowledgeRejectedDormantCreate', 'PublishUncommittedDormantClient',
    'SkipFirstAttachmentRegistration', 'IgnoreSavedAttachName', 'IgnoreSavedAttachCallbacks',
    'IgnoreSavedAttachScopes', 'RejectExactFirstAttachment', 'FirstAttachRekeysClient',
    'RegisterProviderAutoAttaches', 'DormantProjectsNullProviderList', 'CaptureDormantClient',
    'FirstAttachRewritesSavedSettings',
    'DisableExactProviderResave', 'AllowDescribeOnlyProviderResave', 'RequireDescribeGrantForProviderResave',
    'AcceptResaveMissingMetadata', 'AcceptResaveMissingMapping', 'AcceptResaveMetadataURL',
    'AcceptResaveProviderType', 'AllowInitiatedResave', 'RefuseResaveExplicitFalse', 'MislabelResaveInputRefusal',
    'ResaveMissingProviderAsSuccess', 'ResaveUnregisteredProvider', 'ResaveExpiredProviderPin',
    'IgnoreResaveIssuer', 'IgnoreResaveRedirect', 'IgnoreResaveCertificate', 'IgnoreResaveExpiry',
    'IgnoreResaveMapping', 'ResaveProjectsWrongProvider', 'ResaveProjectsRawProfile',
    'ResaveProjectsInitiatedLogin', 'ResaveAdvancesRevision', 'ResaveRewritesProviderProfile', 'ResaveRetiresPending',
}

BASE_MODELS.add('SimpleDBSelectPage')
BASE_INVARIANTS['SimpleDBSelectPage'] = {
    'TypeOK', 'AdmissionBeforeRead',
    'CursorScopeBound', 'ExactCurrentPage',
    'ExactConsumedCursor',
}
REQUIRED_MUTANTS['SimpleDBSelectPage'] = {
    'SkipSyntax', 'SkipPageAuthorization',
    'InspectDeniedRows', 'InspectInvalidCursorRows',
    'AcceptForeignAccount', 'AcceptForeignRegion',
    'IgnoreExactExpression', 'IgnoreConsistency',
    'AcceptRetiredStore', 'AdmitSiblingOperation',
    'AdmitTamperedCursor', 'ReplayIssuanceImage',
    'RepeatCursorItem', 'ResumeAfterLastMatch',
    'SkipFirstDeferred', 'DropMatches',
}
REQUIRED_SOURCE_SCOPES['SimpleDBSelectPage'] = {
    'internal/aws/simpledb/http.go', 'internal/aws/simpledb/pagination.go',
    'internal/aws/simpledb/select.go', 'internal/aws/simpledb/select_grammar.go',
    'internal/server/server.go',
}

BASE_MODELS.add('SimpleDBSelectConsoleEpoch')
BASE_INVARIANTS['SimpleDBSelectConsoleEpoch'] = {
    'TypeOK', 'ReadAdmission', 'BoundedReadRequest', 'SingleCurrentRead', 'CursorOrigin',
    'OnlyCurrentOwner', 'OnlyAcceptedPages', 'CursorMirrorsReply', 'NextOfferedExactly',
    'FailureClearsPage', 'EffectIsolation', 'ChoiceDoesNotObserve',
}
REQUIRED_MUTANTS['SimpleDBSelectConsoleEpoch'] = {
    'AcceptUnadvertised', 'AllowInvalidCriteria', 'BypassItemBusy', 'WidenPageSize',
    'AllowConcurrentQuery', 'CarryCursorOnFreshRun', 'ContinueWithChangedQuery', 'SkipContinuationPage',
    'OfferNextAtEnd', 'HideNextAfterEmpty', 'KeepOwnerOnPrincipal', 'KeepOwnerOnDomain',
    'KeepOwnerOnCriteria', 'KeepOwnerOnNavigation', 'KeepOwnerOnCapability', 'KeepOwnerOnWrite',
    'AcceptObsoleteResult', 'AcceptObsoleteFailure', 'AcceptRepeatedCursor', 'ExposeDenialAsEmpty',
    'DropEmptyContinuation', 'KeepCursorAfterFailure', 'UseAttributeReadAsSearch', 'ReadOnSelection',
    'KeepObservationOnSelection',
}
REQUIRED_SOURCE_SCOPES['SimpleDBSelectConsoleEpoch'] = {
    'internal/server/web/app.js', 'tools/console/src/main.jsx', 'tools/console/src/simpledb-client.mjs',
    'tools/console/src/simpledb.jsx',
}

BASE_MODELS.add('SimpleDBAttributeDelete')
BASE_INVARIANTS['SimpleDBAttributeDelete'] = {
    'NoPhantomItem', 'NoUnacknowledgedChange', 'OnlyEligibleMayAck', 'ExactSurvivors',
}
REQUIRED_MUTANTS['SimpleDBAttributeDelete'] = {'LoseUnselectedValues', 'DropCondition'}
REQUIRED_SOURCE_SCOPES['SimpleDBAttributeDelete'] = {
    'internal/aws/simpledb/delete.go', 'internal/aws/simpledb/http.go', 'internal/aws/simpledb/item.go',
}


BASE_MODELS.add('SimpleDBDomainMetadata')
BASE_INVARIANTS['SimpleDBDomainMetadata'] = {
    'TypeOK', 'ReadRequiresDomainAuthority', 'ExactCommittedTotals',
}
REQUIRED_MUTANTS['SimpleDBDomainMetadata'] = {
    'CountMetadataKeysPerItem', 'LoseMetadataValueBytes', 'AdmitDeniedMetadataRead',
}
REQUIRED_SOURCE_SCOPES['SimpleDBDomainMetadata'] = {
    'internal/aws/simpledb/metadata.go',
    'internal/aws/simpledb/http.go',
}


BASE_MODELS.add('S3MultipartConsolePaging')
BASE_INVARIANTS['S3MultipartConsolePaging'] = {
    'TypeOK',
    'OnlyCanonicalRows',
    'OnlyProgressingCursor',
    'OnlyCompleteListing',
    'NoReadAfterStop',
}
S3_LISTPARTS_MUTATIONS = [{'id': 'BypassRowOrder',
  'edits': [{'old': 'RowsOK(rows, prior) == CanonicalRows(rows, prior)',
             'new': 'RowsOK(rows, prior) == TRUE',
             'count': 1}],
  'expect_invariant': 'OnlyCanonicalRows'},
 {'id': 'BypassCursor',
  'edits': [{'old': 'CursorOK(rows, prior, cursor) == CanonicalCursor(rows, prior, cursor)',
             'new': 'CursorOK(rows, prior, cursor) == TRUE',
             'count': 1}],
  'expect_invariant': 'OnlyProgressingCursor'},
 {'id': 'AcceptUnknownFlag',
  'edits': [{'old': 'FinalFlag(flag) == flag = "final"',
             'new': 'FinalFlag(flag) == flag /= "more"',
             'count': 1}],
  'expect_invariant': 'OnlyCompleteListing'},
 {'id': 'ReturnPartial',
  'edits': [{'old': 'ExposeOnContinue == FALSE', 'new': 'ExposeOnContinue == TRUE', 'count': 1}],
  'expect_invariant': 'OnlyCompleteListing'},
 {'id': 'ContinueAfterStop',
  'edits': [{'old': 'ActiveOK == ~stopped', 'new': 'ActiveOK == TRUE', 'count': 1}],
  'expect_invariant': 'NoReadAfterStop'}]
REQUIRED_MUTANTS['S3MultipartConsolePaging'] = {control['id'] for control in S3_LISTPARTS_MUTATIONS}
REQUIRED_SOURCE_SCOPES['S3MultipartConsolePaging'] = {
    'internal/server/web/app.js',
    'tools/console/src/s3-multipart-parts.mjs',
    'tools/console/src/s3-multipart.jsx',
}


BASE_MODELS.add('S3MultipartPartReceipt')
BASE_INVARIANTS['S3MultipartPartReceipt'] = {'TypeOK', 'ConfirmedReadback', 'CurrentViewNotice', 'NoMutationReplay'}
S3_PART_RECEIPT_MUTATIONS = [
    {'id': 'RequireSuccessfulWrite', 'expect_invariant': 'ConfirmedReadback',
     'edits': [{'old': '           /\\ ack.status = 200 /\\ ack.strong\n',
                'new': '           /\\ ack.strong\n', 'count': 1}]},
    {'id': 'RequireStrongETag', 'expect_invariant': 'ConfirmedReadback',
     'edits': [{'old': '           /\\ ack.status = 200 /\\ ack.strong\n',
                'new': '           /\\ ack.status = 200\n', 'count': 1}]},
    {'id': 'RequireCurrentUpload', 'expect_invariant': 'ConfirmedReadback',
     'edits': [{'old': '/\\ observed.bound /\\ observed.full /\\ observed.seen',
                'new': '/\\ observed.full /\\ observed.seen', 'count': 1}]},
    {'id': 'RequireCompleteListing', 'expect_invariant': 'ConfirmedReadback',
     'edits': [{'old': '/\\ observed.bound /\\ observed.full /\\ observed.seen',
                'new': '/\\ observed.bound /\\ observed.seen', 'count': 1}]},
    {'id': 'RequirePartNumber', 'expect_invariant': 'ConfirmedReadback',
     'edits': [{'old': '           /\\ observed.v.num = ack.part.num\n',
                'new': '', 'count': 1}]},
    {'id': 'RequirePartSize', 'expect_invariant': 'ConfirmedReadback',
     'edits': [{'old': '           /\\ observed.v.size = ack.part.size\n',
                'new': '', 'count': 1}]},
    {'id': 'RequirePartETag', 'expect_invariant': 'ConfirmedReadback',
     'edits': [{'old': '           /\\ observed.v.tag = ack.part.tag\n',
                'new': '', 'count': 1}]},
    {'id': 'FenceRetiredView', 'expect_invariant': 'CurrentViewNotice',
     'edits': [{'old': '           /\\ observed.generation = scope\n',
                'new': '', 'count': 1}]},
    {'id': 'DoNotPublishFromPUT', 'expect_invariant': 'ConfirmedReadback',
     'edits': [{'old': '  /\\ Allowed\n  /\\ phase\' = "done"',
                'new': '  /\\ (phase = "await" \\/ Allowed)\n  /\\ phase\' = "done"', 'count': 1}]},
    {'id': 'DoNotReplayOnRefresh', 'expect_invariant': 'NoMutationReplay',
     'edits': [{'old': '  /\\ phase\' = "refresh" /\\ notice\' = FALSE\n  /\\ UNCHANGED <<stored, scope, writes, ack, observed>>',
                'new': '  /\\ phase\' = "refresh" /\\ notice\' = FALSE\n  /\\ writes\' = writes+1\n  /\\ UNCHANGED <<stored, scope, ack, observed>>', 'count': 1}]},
]
REQUIRED_MUTANTS['S3MultipartPartReceipt'] = {control['id'] for control in S3_PART_RECEIPT_MUTATIONS}
REQUIRED_SOURCE_SCOPES['S3MultipartPartReceipt'] = {
    'internal/server/web/app.js',
    'tools/console/src/s3-multipart-parts.mjs',
    'tools/console/src/s3-multipart.jsx',
}


BASE_MODELS.add('SARPolicyAuthorizationTarget')
BASE_INVARIANTS['SARPolicyAuthorizationTarget'] = {
    'TypeOK', 'ResolvedParentTarget', 'NoUnpermittedEffects',
    'PermittedBehavior', 'ReadPreservesStoredPolicy',
}
SAR_POLICY_TARGET_MUTATIONS = [{'id': 'UseStorageTarget',
  'edits': [{'old': 'IF hasParent THEN "ParentArn" ELSE "Unresolved"',
             'new': 'IF hasParent THEN "StorageIdentity" ELSE "Unresolved"',
             'count': 1}],
  'expect_invariant': 'ResolvedParentTarget'},
 {'id': 'IgnoreApplicationGrant',
  'edits': [{'old': 'target = "ParentArn" /\\ target \\in grants', 'new': 'target = "ParentArn"', 'count': 1}],
  'expect_invariant': 'NoUnpermittedEffects'},
 {'id': 'RejectPermitted',
  'edits': [{'old': 'target = "ParentArn" /\\ target \\in grants', 'new': 'FALSE', 'count': 1}],
  'expect_invariant': 'PermittedBehavior'},
 {'id': 'MutateOnRead',
  'edits': [{'old': 'IF state = "Written" THEN before + 1 ELSE before',
             'new': 'IF state \\in {"Written", "Read"} THEN before + 1 ELSE before',
             'count': 1}],
  'expect_invariant': 'ReadPreservesStoredPolicy'}]
REQUIRED_MUTANTS['SARPolicyAuthorizationTarget'] = {
    control['id'] for control in SAR_POLICY_TARGET_MUTATIONS
}
REQUIRED_SOURCE_SCOPES['SARPolicyAuthorizationTarget'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_compute3.go',
    'internal/aws/catalog/spec.go',
}


BASE_MODELS.add('AzureQueueLifecycle')
BASE_INVARIANTS['AzureQueueLifecycle'] = {'TypeOK', 'Isolation', 'ReadRollbackDurable', 'Rotation', 'ReceiptRequired', 'ExpiryGuard', 'ExpiryRemoval', 'VisibilityAdvance', 'EarlyReceiveBlocked', 'UpdateReceipt', 'InvalidUpdate'}
REQUIRED_MUTANTS['AzureQueueLifecycle'] = {'NoReceiveVisibilityAdvance', 'EarlyReceiveAllowed', 'StaleUpdateAllowed', 'NoUpdateRotation', 'StaleDeleteAllowed', 'RestartLosesState', 'CrossOwnerWrite', 'ExpiredPeekAllowed'}
REQUIRED_SOURCE_SCOPES['AzureQueueLifecycle'] = {'internal/azure/queue/handler.go', 'internal/azure/queue/protocol.go', 'internal/azure/queue/store.go', 'internal/azure/queue/handler_test.go', 'internal/azure/queue/store_test.go', 'internal/azure/queue/expiry_quota_test.go', 'internal/server/cloud_storage.go', 'internal/server/azure_queue_test.go'}


BASE_MODELS.add('AzureQueueOwnerAccess')
BASE_INVARIANTS['AzureQueueOwnerAccess'] = {
    'TypeOK',
    'FixedParticipant',
    'OnlyCurrentDiscovery',
    'NewestObservationRetained',
    'DiscoveryAuthority',
    'PresentationOwnerOnly',
    'ReferenceGetAuthorized',
    'ReferenceAccountIsConfigured',
    'NativePermissionBoundary',
}
REQUIRED_MUTANTS['AzureQueueOwnerAccess'] = {
    'SwitchFixedIdentity',
    'IgnoreDiscoveryEpoch',
    'PermitLateObservationOverwrite',
    'DiscoverWithoutOwner',
    'DiscoverForHandoff',
    'ReferenceAllowsNonGet',
    'ReferenceAllowsHandoff',
    'ReferenceUsesRequestHint',
    'ReferenceSubstitutesPrincipal',
    'NativeAllowsOtherAccount',
    'NativeRequiresVisibleConsole',
    'NativeAllowsAwsHandoff',
}
REQUIRED_SOURCE_SCOPES['AzureQueueOwnerAccess'] = {
    'internal/server/azure_queue_reference.go',
    'internal/azure/queue/openapi.go',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/main.jsx',
    'internal/server/server.go',
    'internal/server/cloud_storage.go',
    'internal/azure/queue/handler.go',
    'internal/server/web/app.js',
}


BASE_MODELS.add('SNSSubscriptionReadback')
BASE_INVARIANTS['SNSSubscriptionReadback'] = {
    'TypeOK',
    'ReadDoesNotChangeStore',
    'AuthorizationTargetsParent',
    'LookupRequiresAuthorization',
    'NoAuditResurrection',
    'RetainedJoinIsExact',
    'TypedShortCircuit',
    'ReplyMatchesSnapshot',
    'OnlySuccessReturnsAttributes',
}
REQUIRED_MUTANTS['SNSSubscriptionReadback'] = {
    'SkipRequestRegion',
    'AuthorizePeerTopic',
    'LookupBeforeAuthorization',
    'JoinIgnoresSubscriptionArn',
    'JoinIgnoresStoredParent',
    'JoinIgnoresStoredRegion',
    'RecoverFromDeliveryHistory',
    'InvalidArnAsNotFound',
    'DenialAsNotFound',
    'MissingRowAsParameterError',
    'ReadFailureAsNotFound',
    'ReadDeletesHistory',
    'ReplyUsesLaterStore',
    'HardcodeReturnedDescriptor',
    'ReturnAttributesOnError',
    'EmitRawDeliveryTrue',
}
REQUIRED_SOURCE_SCOPES['SNSSubscriptionReadback'] = {
    'internal/aws/sns.go',
    'internal/aws/sns_store.go',
    'internal/aws/sns_sqs_fanout.go',
    'internal/aws/sns_subscription_attributes_test.go',
    'test/e2e/sns_subscription_readback.py',
}


BASE_MODELS.add('SNSConsoleResponseAdmission')
BASE_INVARIANTS['SNSConsoleResponseAdmission'] = {
    'TypeOK',
    'MountRequiresCapabilityAndNoHandoff',
    'KeyedOwnerMatchesScope',
    'OnlyOneCurrentFlight',
    'NoLateVisibleEffect',
    'AbortInhibitsCallback',
    'OnlyCurrentTopicUpdates',
    'OnlyCurrentTopicChoices',
}
REQUIRED_MUTANTS['SNSConsoleResponseAdmission'] = {
    'AdmitBoundHandoff',
    'IgnoreMissingUnsubscribe',
    'RequireExactlyFourActions',
    'AdmitBeforeBootstrap',
    'IgnoreOperationsArrayShape',
    'OmitRegionFromKey',
    'OmitPrincipalFromKey',
    'OmitNavigationFromKey',
    'AllowOverlappingTopicRequests',
    'RouteLateResponseToMatchingKey',
    'IgnoreAbortedSignal',
    'LateFinallyClearsCurrentFlight',
}
REQUIRED_SOURCE_SCOPES['SNSConsoleResponseAdmission'] = {
    'tools/console/src/main.jsx',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/sns.jsx',
    'tools/console/src/sns-client.mjs',
    'internal/server/web/app.js',
}


# Provider-owned EC2 -> RDS observation only, never permission for later I/O.
BASE_MODELS.add('RDSGuestPeerPreflight')
BASE_INVARIANTS['RDSGuestPeerPreflight'] = {
    'TypeOK',
    'CanonicalGuest',
    'SameProviderOwner',
    'CurrentPrivateGeneration',
    'DestinationIngress',
    'SnapshotClosedBeforeHost',
    'HostAuthenticated',
    'LiveAtReturn',
    'ObservationOnly',
    'DenialDoesNotRetireOwner',
    'HealthyObservation',
    'DestinationAtFinalSnapshot',
    'FinalSnapshotCommitted',
    'OriginalGroupBeforeProbe',
    'OriginalGroupAtFinalSnapshot',
    'MatchingGroupSnapshotRevisions',
}
REQUIRED_MUTANTS['RDSGuestPeerPreflight'] = {
    'AcceptBorrowedGuest',
    'AcceptForeignProvider',
    'SkipOwnedGeneration',
    'SkipNativePrivateBindings',
    'UseSourceSG',
    'IgnoreProtocol',
    'IgnorePort',
    'IgnoreNICAddressRange',
    'IgnoreFailedCommit',
    'AcceptFailedHostSCRAM',
    'ProbeWithSnapshotOpen',
    'SkipNICRecheck',
    'SkipCommandRecheck',
    'IssueReusablePermit',
    'RetireOwnerOnPeerDenial',
    'DenyAllHealthyGuests',
    'AcceptLostDestinationAfterInitialRead',
    'IgnoreFailedFinalCommit',
    'SkipCommittedPostProbeSnapshot',
    'AcceptReplacementBeforeProbe',
    'AcceptReplacementAfterProbe',
    'AcceptChangedGroupRevision',
    'RefuseInPlaceRevision',
}
REQUIRED_SOURCE_SCOPES['RDSGuestPeerPreflight'] = {
    'internal/aws/catalog/rds_guest_peer_linux_amd64.go',
    'internal/aws/catalog/rds_owned_runtime_linux_amd64.go',
    'internal/aws/catalog/rds_private_postgres_topology.go',
    'internal/aws/ec2_completed_guest_unix.go',
    'internal/aws/rds_guest_peer_linux_amd64.go'
}


# Detached internet gateways: persistence, ownership and confirmed UI readback.
BASE_MODELS.add('EC2InternetGatewayLifecycle')
BASE_INVARIANTS['EC2InternetGatewayLifecycle'] = {
    'TypeOK',
    'Authorized',
    'TaggedCreation',
    'NativeOwnership',
    'DependentRowsPreserved',
    'DurableMutation',
    'FaithfulRead',
    'ExactConfirmation',
    'ConfirmedNotice',
}
REQUIRED_MUTANTS['EC2InternetGatewayLifecycle'] = {
    'IgnoreRegionalAuthorization',
    'IgnoreScopedHandoff',
    'IgnoreActionGrant',
    'IgnoreTagGrant',
    'AdoptStackGateway',
    'DeleteReferencedGateway',
    'AcknowledgeFailedPersistence',
    'ProjectCorruptGraph',
    'ReadMissingExactID',
    'InventAttachment',
    'NoticeBeforeReadback',
    'AcceptStaleReadback',
    'AcceptWrongRegionReadback',
    'AcceptUnmatchedReadback',
}
REQUIRED_SOURCE_SCOPES['EC2InternetGatewayLifecycle'] = {
    'internal/aws/ec2_internet_gateways.go',
    'internal/aws/ec2_internet_gateway_store.go',
    'internal/aws/ec2_internet_gateway_attachment_store.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_vpc.go',
    'internal/server/server.go',
    'tools/console/src/ec2-internet-gateways.mjs',
    'tools/console/src/ec2-vpc-internet-gateways.jsx',
    'tools/console/src/ec2-readonly.jsx',
    'tools/console/src/main.jsx',
    'internal/server/web/app.js',
}


# Detached internet gateway pagination and complete publication.
BASE_MODELS.add('EC2InternetGatewayInventoryPages')
BASE_INVARIANTS['EC2InternetGatewayInventoryPages'] = {
    'TypeOK',
    'PageAuthorized',
    'PageBounded',
    'PageFenced',
    'ContinuationBound',
    'CompletePublication',
}
REQUIRED_MUTANTS['EC2InternetGatewayInventoryPages'] = {
    'SkipNewPageAuthorization',
    'AcceptAnonymousCursor',
    'AcceptExactIDCombination',
    'IgnoreRequestedLimit',
    'OverfullPage',
    'IgnoreWireBound',
    'AcceptRepeatedOrSkippedRows',
    'AcceptStaleConsolePage',
    'SkipMAC',
    'CrossRegionCursor',
    'CrossCallerCursor',
    'SwitchPageSizeCursor',
    'ContinueOnNewSnapshot',
    'RenderPartialInventory',
    'AcceptEmptyContinuation',
}
REQUIRED_SOURCE_SCOPES['EC2InternetGatewayInventoryPages'] = {
    'internal/aws/cloudformation.go',
    'internal/aws/ec2_internet_gateway_page.go',
    'internal/aws/ec2_internet_gateways.go',
    'internal/aws/ec2_read.go',
    'internal/server/server.go',
    'tools/console/src/ec2-internet-gateways.mjs',
    'internal/server/web/app.js',
}


# Bounded native Internet Gateway-to-VPC relation and confirmed readback.
BASE_MODELS.add('EC2InternetGatewayAttachment')
BASE_INVARIANTS['EC2InternetGatewayAttachment'] = {
    'TypeOK',
    'OneGatewayPerVPC',
    'ExactMutation',
    'Authority',
    'Committed',
    'ReadbackFence',
    'ConfirmedNotice',
}
REQUIRED_MUTANTS['EC2InternetGatewayAttachment'] = {
    'AdmitUnscopedMutation',
    'SkipGatewayGrant',
    'SkipVPCGrant',
    'AdoptStackResource',
    'IgnoreStackDeclaration',
    'IgnoreStackClaim',
    'ApplyDryRun',
    'AcceptUnconfirmedPersistence',
    'MoveAttachedGateway',
    'AttachToOccupiedVPC',
    'DetachWrongPair',
    'DetachReferencedGateway',
    'AcceptStaleExact',
    'IgnoreExactReadback',
    'AcceptPartialOrStaleList',
    'PublishBeforeVerifiedList',
}
REQUIRED_SOURCE_SCOPES['EC2InternetGatewayAttachment'] = {
    'internal/aws/ec2_internet_gateway_attachment_store.go',
    'internal/aws/ec2_internet_gateway_store.go',
    'internal/aws/ec2_internet_gateways.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_vpc.go',
    'tools/console/src/ec2-internet-gateways.mjs',
    'tools/console/src/ec2-vpc-internet-gateways.jsx',
    'internal/server/web/app.js',
}

# Native IPv4 default route write and exact current-scope readback.
BASE_MODELS.add('EC2NativeDefaultRouteLifecycle')
BASE_INVARIANTS['EC2NativeDefaultRouteLifecycle'] = {
    'TypeOK',
    'OwnedGraph',
    'GrantAndScope',
    'AtomicEffect',
    'ExactReadback',
    'VerifiedNotice',
}
REQUIRED_MUTANTS['EC2NativeDefaultRouteLifecycle'] = {
    'AdmitStaleOrForeignActor',
    'IgnoreRouteTableGrant',
    'AdoptCFNRouteTable',
    'AdoptCFNGateway',
    'IgnoreOwnershipClaim',
    'IgnoreStackDeclaration',
    'ApplyDryRun',
    'ApplyAtQuota',
    'AcknowledgeFailedReadback',
    'AllowForeignGatewayTarget',
    'AllowDetachedGatewayTarget',
    'OverwriteExistingRoute',
    'DeleteAbsentRoute',
    'OrphanSavedRoute',
    'AcceptOldScopeRead',
    'AcceptPartialRead',
    'AcceptDifferentTable',
    'AcceptWrongSavedTarget',
    'PublishBeforeRead',
    'KeepNoticeOnScopeChange',
}
REQUIRED_SOURCE_SCOPES['EC2NativeDefaultRouteLifecycle'] = {
    'internal/aws/ec2_internet_gateway_attachment_store.go',
    'internal/aws/ec2_internet_gateway_store.go',
    'internal/aws/ec2_native_default_route_query.go',
    'internal/aws/ec2_native_default_route_store.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_route_tables_native.go',
    'internal/aws/ec2_route_tables_read.go',
    'internal/aws/ec2_vpc.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-native-route-tables.mjs',
    'tools/console/src/ec2-readonly.jsx',
    'tools/console/src/ec2-vpc-native-route-tables.jsx',
    'tools/console/src/main.jsx',
}

BASE_MODELS.add('EC2NativeIPv4RouteSet')
BASE_INVARIANTS['EC2NativeIPv4RouteSet'] = {
    'TypeOK',
    'OwnedCanonical',
    'PerTableLimit',
    'AtomicClass',
    'ExactRouteEffect',
    'CompleteReadback',
    'ConfirmedNotice',
}
REQUIRED_MUTANTS['EC2NativeIPv4RouteSet'] = {
    'AdmitReservedDestination',
    'SkipAliasCanonicalization',
    'AdmitNonExactDelete',
    'ReplaceCanonicalDuplicate',
    'SkipTableCapacity',
    'AdoptForeignOwner',
    'AcceptWrongGateway',
    'ApplyDeniedWrite',
    'ApplyDryRun',
    'CommitWithoutStorageReadback',
    'EraseSiblingRoute',
    'IgnoreSiblingReadback',
    'ConfirmWrongTable',
    'ConfirmIncompleteReply',
    'ReuseEarlierScope',
    'PublishWithoutReadback',
}
REQUIRED_SOURCE_SCOPES['EC2NativeIPv4RouteSet'] = {
    'internal/aws/ec2_native_default_route_query.go',
    'internal/aws/ec2_native_default_route_store.go',
    'internal/aws/ec2_internet_gateway_store.go',
    'internal/aws/ec2_vpc.go',
    'internal/aws/ec2_route_tables_native.go',
    'internal/aws/ec2_route_tables_read.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-ipv4-route-prefix.mjs',
    'tools/console/src/ec2-native-route-tables.mjs',
    'tools/console/src/ec2-readonly.jsx',
    'tools/console/src/ec2-response.mjs',
    'tools/console/src/ec2-route-tables.mjs',
    'tools/console/src/ec2-vpc-native-route-tables.jsx',
    'tools/console/src/main.jsx',
}

BASE_MODELS.add('EC2RouteTableInventoryPages')
BASE_INVARIANTS['EC2RouteTableInventoryPages'] = {
    'TypeOK',
    'PageAuthorized',
    'PageBounds',
    'ScopedContinuation',
    'CurrentAssembly',
    'CompletePublication',
    'ExactWriteReadback',
}
REQUIRED_MUTANTS['EC2RouteTableInventoryPages'] = {
    'RequirePageIAM',
    'RequireBoundActor',
    'AdmitExactIDWithPaging',
    'AdmitInvalidPageSize',
    'SkipVerifiedRegionalGraph',
    'IgnoreEncodedByteBound',
    'OverfullTerminalPage',
    'AdmitEmptyContinuation',
    'AdmitShortNonterminalPage',
    'SkipCursorSeal',
    'ReuseAcrossRegion',
    'ReuseOtherActor',
    'ChangeSubnetsOnResume',
    'ChangeLimitOnResume',
    'ContinueAcrossSavedSnapshots',
    'AdmitRepeatedOrDisorderedRows',
    'UseRetiredScopeReply',
    'PublishBeforeTerminal',
    'ConfirmWriteWithWrongSavedState',
}
REQUIRED_SOURCE_SCOPES['EC2RouteTableInventoryPages'] = {
    'internal/aws/cloudformation.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_vpc.go',
    'internal/aws/ec2_route_tables_read.go',
    'internal/aws/ec2_route_table_page.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-response.mjs',
    'tools/console/src/ec2-route-table-pages.mjs',
    'tools/console/src/ec2-route-tables.mjs',
    'tools/console/src/ec2-native-route-tables.mjs',
    'tools/console/src/ec2-vpc-route-tables.jsx',
    'tools/console/src/ec2-vpc-native-route-tables.jsx',
}

BASE_MODELS.add('EC2NativeRouteAssociationReplacement')
BASE_INVARIANTS['EC2NativeRouteAssociationReplacement'] = {
    'TypeOK',
    'ExactOutcome',
    'NoEffectOnRefusal',
    'OneExplicit',
    'ExactMove',
    'OtherStateUnchanged',
    'ConfirmedNotice',
    'RetiredRetryNeverApplies',
}
REQUIRED_MUTANTS['EC2NativeRouteAssociationReplacement'] = {
    'RequireScopedSession',
    'RequireResolvedRegion',
    'RetainCFNIncumbent',
    'RequireDestinationGrant',
    'RequireIncumbentGrant',
    'RequireSubnetGrant',
    'RequireDistinctDestination',
    'RequireSameVPC',
    'RetainCFNDestination',
    'RequireNoCFNClaim',
    'RequireNoCFNDeclaration',
    'RejectStorageFault',
    'RejectDurableDrift',
    'DryRunNeverWrites',
    'RemoveRetiredID',
    'GenerateDistinctID',
    'PreserveSibling',
    'NoRouteChanges',
    'RequireReadback',
    'RequireCompleteReadback',
    'RequireSourceReadback',
    'RequireExactNewReadback',
    'RequireRetiredAbsence',
    'RequireSiblingReadback',
    'RequireCurrentView',
    'RejectRetiredReplay',
}
REQUIRED_SOURCE_SCOPES['EC2NativeRouteAssociationReplacement'] = {
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_network.go',
    'internal/aws/ec2_internet_gateway_store.go',
    'internal/aws/ec2_route_association_native_query.go',
    'internal/aws/ec2_route_association_native_store.go',
    'internal/aws/ec2_route_association_replace.go',
    'internal/aws/ec2_route_tables_native.go',
    'internal/aws/ec2_route_tables_read.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-native-route-tables.mjs',
    'tools/console/src/ec2-route-table-pages.mjs',
    'tools/console/src/ec2-readonly.jsx',
    'tools/console/src/ec2-vpc-native-route-tables.jsx',
    'tools/console/src/main.jsx',
}


BASE_MODELS.add('EC2NativeSubnetPublicIPv4')
BASE_INVARIANTS['EC2NativeSubnetPublicIPv4'] = {
    'TypeOK',
    'ExactAdmission',
    'RefusalNoEffect',
    'ExactPreference',
    'SameFrame',
    'CurrentConfirmedNotice',
    'NoReplay',
}
REQUIRED_MUTANTS['EC2NativeSubnetPublicIPv4'] = {
    'RequireSubnetGrant',
    'RejectScopedHandoff',
    'RequireSameRegion',
    'RequireExistingSubnet',
    'KeepStackOwnership',
    'RejectRetainedClaim',
    'RejectRetainedDeclaration',
    'RequireBooleanInput',
    'RejectStoreFailure',
    'RejectStorageDrift',
    'NeverPersistRefusal',
    'PersistTheRequestedBoolean',
    'DoNotAdvanceIdempotentRevision',
    'PreserveSiblingAndTopology',
    'RequirePostWriteRead',
    'RequireCompleteRead',
    'RequireSameTarget',
    'RequireRequestedValue',
    'RequireCurrentView',
    'NoRetryOnRefresh',
}
REQUIRED_SOURCE_SCOPES['EC2NativeSubnetPublicIPv4'] = {
    'internal/aws/ec2_internet_gateway_store.go',
    'internal/aws/ec2_network.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_subnet_native.go',
    'internal/aws/ec2_vpc.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-native-subnets.mjs',
    'tools/console/src/ec2-readonly.jsx',
    'tools/console/src/ec2-vpc-native-subnets.jsx',
    'tools/console/src/main.jsx',
}


BASE_MODELS.add('EC2NativeVPCMainRoute')
BASE_INVARIANTS['EC2NativeVPCMainRoute'] = {
    'TypeOK',
    'AtomicPairedSlot',
    'OwnedLocalOnly',
    'NoImplicitWire',
    'CountersExcludeLocal',
    'RetainedFencesDelete',
    'ReadInvalidRefuses',
    'UnrelatedOwnershipUnchanged',
    'EffectiveNeedsFreshInventories',
    'EffectiveOnlyUnassociated',
}
REQUIRED_MUTANTS['EC2NativeVPCMainRoute'] = {
    'CreateUnpaired',
    'OmitAutomaticLocal',
    'DeleteMainDirect',
    'DropReferenceFence',
    'DropFinalFence',
    'InventExplicitBinding',
    'ChargeAutomaticRoute',
    'IgnoreIndependentDeclaration',
    'RewriteLegacy',
    'AdmitEffectiveDeniedSubnets',
    'AdmitEffectivePartialTables',
    'AdmitEffectiveStaleScope',
    'IgnoreUnconfirmedEffectiveOwnership',
    'DoubleCountExplicitSubnet',
}
REQUIRED_SOURCE_SCOPES['EC2NativeVPCMainRoute'] = {
    'internal/aws/ec2_native_default_route_store.go',
    'internal/aws/ec2_native_vpc_main_route.go',
    'internal/aws/ec2_network.go',
    'internal/aws/ec2_route_tables_native.go',
    'internal/aws/ec2_route_tables_native_query.go',
    'internal/aws/ec2_route_tables_read.go',
    'internal/aws/ec2_vpc.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-native-route-tables.mjs',
    'tools/console/src/ec2-readonly.jsx',
    'tools/console/src/ec2-response.mjs',
    'tools/console/src/ec2-route-table-pages.mjs',
    'tools/console/src/ec2-route-tables.mjs',
    'tools/console/src/ec2-vpc-native-route-tables.jsx',
}


BASE_MODELS.add('EC2InstanceStackConsole')
BASE_INVARIANTS['EC2InstanceStackConsole'] = {'NoGuestLivenessClaim',
 'QualifiedMutation',
 'ReceiptBelongsToView',
 'SingleMutation',
 'TypeOK',
 'VerifiedMeansMatch'}
REQUIRED_MUTANTS['EC2InstanceStackConsole'] = {'AcceptRetiredReceipt',
 'ApproveMismatchedRead',
 'InventGuestLiveness',
 'MutateOnCheckAgain',
 'OfferParticipant',
 'OmitCurrentCapability',
 'ReceiptAsCompletion'}
REQUIRED_SOURCE_SCOPES['EC2InstanceStackConsole'] = {'internal/aws/ec2_cloudformation_runtime_unix.go',
 'internal/server/battle_runtime_unix.go',
 'internal/server/ec2_instance_stack_launch.go',
 'internal/server/sakura_provider.go',
 'internal/server/server.go',
 'internal/server/web/app.js',
 'tools/console/src/ec2-instance-stack-launch.jsx',
 'tools/console/src/ec2-instance-stack-launch.mjs',
 'tools/console/src/ec2-readonly.jsx',
 'tools/console/src/main.jsx'}
EC2INSTANCESTACKCONSOLE_MUTATIONS = [{'id': 'OmitCurrentCapability',
  'edits': [{'old': '    /\\ view.allow\n    /\\ view.writes = 0',
             'new': '    /\\ TRUE\n    /\\ view.writes = 0',
             'count': 1}],
  'expect_invariant': 'QualifiedMutation'},
 {'id': 'OfferParticipant',
  'edits': [{'old': '!.allow = Eligible, !.qualified = Eligible',
             'new': '!.allow = (actor = "participant" /\\ liveConfig) \\/ Eligible, !.qualified = Eligible',
             'count': 1}],
  'expect_invariant': 'QualifiedMutation'},
 {'id': 'AcceptRetiredReceipt',
  'edits': [{'old': 'AcceptReceipt ==\n    /\\ flight.kind = "write"\n    /\\ flight.epoch = epoch',
             'new': 'AcceptReceipt ==\n    /\\ flight.kind = "write"\n    /\\ TRUE',
             'count': 1}],
  'expect_invariant': 'ReceiptBelongsToView'},
 {'id': 'ReceiptAsCompletion',
  'edits': [{'old': '!.phase = "accepted", !.receiptFrom = flight.epoch',
             'new': '!.phase = "verified", !.receiptFrom = flight.epoch',
             'count': 1}],
  'expect_invariant': 'VerifiedMeansMatch'},
 {'id': 'ApproveMismatchedRead',
  'edits': [{'old': 'IF completeMatch THEN "verified" ELSE "unconfirmed"', 'new': '"verified"', 'count': 1}],
  'expect_invariant': 'VerifiedMeansMatch'},
 {'id': 'MutateOnCheckAgain',
  'edits': [{'old': 'view\' = [view EXCEPT !.phase = "checking"]',
             'new': 'view\' = [view EXCEPT !.phase = "checking", !.writes = @ + 1]',
             'count': 1}],
  'expect_invariant': 'SingleMutation'},
 {'id': 'InventGuestLiveness',
  'edits': [{'old': '!.evidence = completeMatch, !.guestClaim = FALSE',
             'new': '!.evidence = completeMatch, !.guestClaim = TRUE',
             'count': 1}],
  'expect_invariant': 'NoGuestLivenessClaim'}]


# Selected-VPC DNS and Resource Map are separate formal obligations.
BASE_MODELS.add('EC2VPCDNSAttributes')
BASE_INVARIANTS['EC2VPCDNSAttributes'] = {
    'TypeOK',
    'ExactReceipt',
    'Frame',
    'RefusalOrReadUnchanged',
    'ExactSetting',
    'NoSpuriousRevision',
}
REQUIRED_MUTANTS['EC2VPCDNSAttributes'] = {
    'IgnoreExactVpcGrant',
    'WriteStackVpc',
    'IgnoreDNSDependency',
    'AlwaysAdvanceGeneration',
}
REQUIRED_SOURCE_SCOPES['EC2VPCDNSAttributes'] = {
    'internal/aws/ec2_native_vpc_main_repair.go',
    'internal/aws/ec2_native_vpc_main_route.go',
    'internal/aws/ec2_network.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_vpc.go',
    'internal/aws/ec2_vpc_dns.go',
}


BASE_MODELS.add('EC2VpcResourceMap')
BASE_INVARIANTS['EC2VpcResourceMap'] = {
    'TypeOK',
    'AssociationQualityExact',
    'ExplicitNeedsEvidence',
    'MainNeedsWitness',
    'ExactAttachedGatewayEdges',
    'GatewayFailureNotEmpty',
    'GatewayHoleReported',
}
REQUIRED_MUTANTS['EC2VpcResourceMap'] = {
    'IgnoreAssociationConflict',
    'InventExplicitForAbsent',
    'InventUnseenMain',
    'AcceptStackNativeMarkers',
    'AllowDetachedOrPeerRoute',
    'IgnoreAttachmentWitness',
    'TreatDeniedAsEmpty',
    'HidePartialMissingTarget',
    'DropOtherConfirmedRoute',
}
REQUIRED_SOURCE_SCOPES['EC2VpcResourceMap'] = {
    'internal/server/web/app.js',
    'tools/console/src/ec2-vpc-resource-map.jsx',
    'tools/console/src/ec2-vpc-topology-read.mjs',
}


BASE_MODELS.add('EC2LegacyNativeMainRepair')
BASE_INVARIANTS['EC2LegacyNativeMainRepair'] = {
    'TypeOK',
    'AtomicRepair',
    'OneStoredRow',
    'ExactAdmission',
    'NoPartialRefusal',
    'PlanAndRepeatAreReadOnly',
    'RetainedFrame',
}
REQUIRED_MUTANTS['EC2LegacyNativeMainRepair'] = {
    'PartialNativeMain',
    'CountSyntheticAssociation',
    'SkipOperatorOwnership',
    'AllowAmbiguousOwner',
    'UseOriginalDirectly',
    'IgnoreStalePlan',
    'IgnoreFullQuota',
    'AllowDependentCascade',
    'AcknowledgeLateRefusal',
    'CommitRefusedPartial',
    'PlanWrites',
    'ReapplyWrites',
    'AlterRetainedAssociation',
}
REQUIRED_SOURCE_SCOPES['EC2LegacyNativeMainRepair'] = {
    'cmd/simulator/ec2_native_main_route_repair.go',
    'cmd/simulator/ec2_native_main_route_repair_other.go',
    'cmd/simulator/ec2_native_main_route_repair_posix.go',
    'cmd/simulator/main.go',
    'internal/aws/ec2_native_vpc_main_repair.go',
    'internal/aws/ec2_native_vpc_main_route.go',
    'internal/aws/ec2_network.go',
    'internal/aws/ec2_route_tables_native.go',
    'internal/aws/ec2_route_tables_read.go',
    'internal/aws/ec2_vpc.go',
}


# These signed-base models were already registered but omitted from the required guards.
# Pin the existing rows exactly; this does not change an invariant, mutant, or implementation.
BASE_MODELS.update({
    'BattleDisruptionRoleCleanup',
    'EC2RegionalSubnetConsole',
    'EC2VPCCreateForm',
    'EC2VpcConsoleNavigation',
})
BASE_INVARIANTS.update({
    'BattleDisruptionRoleCleanup': {
        'ForeignStatePreserved',
        'KnownRoleCleanedAfterFailedWork',
        'NoDeleteWithInlinePolicy',
        'NoFailedGradeReport',
        'NoUnconfirmedCleanupReport',
        'TypeOK',
    },
    'EC2RegionalSubnetConsole': {
        'ConfirmedInventoryBeforeWrite',
        'CurrentScopeOnly',
        'NoUnreconciledRetry',
        'OnlyNativeParentWrites',
        'ReadbackBeforeDetail',
        'TypeOK',
    },
    'EC2VPCCreateForm': {
        'ConfirmedBeforeSuccess',
        'DiscardRetiredRead',
        'InvalidDraftNeverWrites',
        'NativeAndStackRemainDistinct',
        'PairedNeedsOperator',
        'TypeOK',
    },
    'EC2VpcConsoleNavigation': {
        'AdvertisedOnly',
        'CurrentRegionAndView',
        'CurrentWriteOwnsLease',
        'NoLocalDepartureDuringWrite',
        'TypeOK',
        'VerifiedDisplay',
    },
})
REQUIRED_MUTANTS.update({
    'BattleDisruptionRoleCleanup': {
        'DeleteDifferentIdentity',
        'IgnoreMissingRoleReadback',
        'ReportEvenAfterFailedGrading',
        'SkipCleanupOnGradeException',
        'SkipInlinePolicyRemoval',
    },
    'EC2RegionalSubnetConsole': {
        'AcceptRetiredView',
        'AllowStackParent',
        'RetryUnknownWrite',
        'ShowUnverifiedDetail',
        'WriteWithoutRegionalInventory',
    },
    'EC2VPCCreateForm': {
        'OfferPairedToNativeOnly',
        'ShowSuccessWithoutConfirmation',
        'SubmitInvalidDraft',
        'TreatStackAsNative',
        'UseRetiredRead',
    },
    'EC2VpcConsoleNavigation': {
        'AcceptRetiredView',
        'AllowLocalDeparture',
        'DispatchUnadvertised',
        'DisplayUnverified',
        'ReleaseNewerLease',
    },
})
REQUIRED_SOURCE_SCOPES.update({
    'BattleDisruptionRoleCleanup': {
        'test/battle/image/test_rehearsal_operator_role.py',
        'test/battle/rehearsal.py',
    },
    'EC2RegionalSubnetConsole': {
        'internal/server/web/app.js',
        'test/console/ec2_subnets_console_browser.cjs',
        'tools/console/src/ec2-native-subnets.mjs',
        'tools/console/src/ec2-subnet-console-route.mjs',
        'tools/console/src/ec2-subnets-console.jsx',
        'tools/console/src/main.jsx',
        'tools/console/test/ec2-subnet-console.test.mjs',
    },
    'EC2VPCCreateForm': {
        'internal/server/web/app.js',
        'test/console/ec2_vpc_create_browser.cjs',
        'tools/console/src/ec2-readonly.jsx',
        'tools/console/src/ec2-vpc-create.jsx',
        'tools/console/src/ec2-vpc-subnet-fields.jsx',
        'tools/console/src/ec2-vpc-subnet.mjs',
        'tools/console/src/main.jsx',
        'tools/console/test/ec2-vpc-subnet.test.mjs',
    },
    'EC2VpcConsoleNavigation': {
        'internal/server/web/app.js',
        'test/console/ec2_vpc_network_navigation_browser.cjs',
        'tools/console/src/ec2-internet-gateway-console.mjs',
        'tools/console/src/ec2-internet-gateway-page.jsx',
        'tools/console/src/ec2-network-acl-inventory.jsx',
        'tools/console/src/ec2-network-acls.mjs',
        'tools/console/src/ec2-readonly.jsx',
        'tools/console/src/ec2-route-table-console.jsx',
        'tools/console/src/ec2-route-table-console.mjs',
        'tools/console/src/ec2-security-group-inventory.mjs',
        'tools/console/src/ec2-security-groups-console.jsx',
        'tools/console/src/ec2-subnets-console.jsx',
        'tools/console/src/ec2-vpc-native-route-tables.jsx',
        'tools/console/src/ec2-vpc-navigation.mjs',
        'tools/console/src/ec2-vpc-resource-view.jsx',
        'tools/console/src/ec2-vpc-security-groups.jsx',
        'tools/console/src/main.jsx',
        'tools/console/test/ec2-vpc-navigation.test.mjs',
    },
})


# Exact detached ACL entry metadata rules, not the ACL lifecycle or packet path.
BASE_MODELS.add('EC2DetachedNetworkACLRules')
BASE_INVARIANTS['EC2DetachedNetworkACLRules'] = {
    'TypeOK',
    'ScopeFrame',
    'OnlyEditablePersisted',
    'AtomicGeneration',
    'ExactNativeOperation',
    'ExactReadProjection',
    'VerifiedSelectedConsole',
}
REQUIRED_MUTANTS['EC2DetachedNetworkACLRules'] = {
    'AllowForeignRegion',
    'AllowForeignOwnedRow',
    'AllowWrongParent',
    'AllowPersistentCFNClaim',
    'AllowAttachedRow',
    'AllowCorruptGeneration',
    'AllowDifferentIAMAction',
    'AllowDifferentIAMResource',
    'IgnoreIndependentCFNDeclaration',
    'AllowExtraneousQueryShape',
    'ModifyPeerFrame',
    'TreatTerminalAsEditable',
    'LosePerDirectionLimit',
    'KeepUnknownIPv4HostBits',
    'AllProtocolKeepsPorts',
    'AllowTCPWithoutPortPair',
    'AllowReversedUDPPorts',
    'AllowNonIPv4Prefix',
    'AllowUnsupportedProtocol',
    'CountsEqualReplaceAsUpdate',
    'OnlyIncrementSQLGeneration',
    'ForgetUpdatedEmptyRecord',
    'KeyDropsDirection',
    'CreateOverwritesExistingNumber',
    'ReplaceCreatesMissingSlot',
    'IgnoreFailedSQLWrite',
    'IgnoreExactRowReread',
    'IgnorePostWriteClaim',
    'IgnoreGenerationOverflow',
    'AcknowledgeCommitRefusal',
    'ReadStaleSlots',
    'ReturnWrongTerminalVerdict',
    'ProjectUnorderedEditableRows',
    'InventSubnetAssociation',
    'ClaimPacketEnforcement',
    'AllowUnadvertisedConsole',
    'SkipExactPreWriteRule',
    'IgnoreConsoleDirectionCapacity',
    'AcceptFalseWriteReturn',
    'AcceptOtherACLReadback',
    'AcceptDifferentRuleReadback',
    'PublishRetiredConsoleResult',
}
REQUIRED_SOURCE_SCOPES['EC2DetachedNetworkACLRules'] = {
    'internal/aws/ec2_network.go',
    'internal/aws/ec2_network_acl.go',
    'internal/aws/ec2_network_acl_entry.go',
    'internal/aws/ec2_network_acl_store.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_vpc.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-network-acl-inventory.jsx',
    'tools/console/src/ec2-network-acls.mjs',
}

# Exact one-tag native VPC metadata and the selected Console receipt.
BASE_MODELS.add('EC2NativeVPCTags')
BASE_INVARIANTS['EC2NativeVPCTags'] = {
    'TypeOK',
    'ExactNativeAdmission',
    'ExactTagEffect',
    'AtomicTagCommit',
    'NonTagFrame',
    'ExactConsoleRequest',
    'VerifiedConsoleOutcome',
    'NoConfirmationRollback',
}
REQUIRED_MUTANTS['EC2NativeVPCTags'] = {
    'IgnoreRegionalTarget',
    'IgnoreVPCIdentity',
    'IgnoreGrantedAction',
    'IgnoreGrantedRegion',
    'IgnoreGrantedVPC',
    'AdmitSecondResource',
    'AdmitSecondTag',
    'AdmitMissingTagKey',
    'AdmitInvalidTagText',
    'AdmitCFNOwner',
    'IgnorePersistentCFNClaim',
    'IgnoreIndependentCFNDeclaration',
    'IgnoreMainSlotFence',
    'RewriteNoncanonicalDocument',
    'IgnoreGenerationWitness',
    'AllowReservedPrefix',
    'AllowOmittedCreate',
    'AllowFiftyFirstTag',
    'RejectReplacementAtQuota',
    'TreatEmptyDeleteAsOmitted',
    'RefuseKeyOnlyDeletion',
    'DeleteDifferentValue',
    'PhysicallyRewriteIdenticalTag',
    'PhysicallyRewriteMissingDeletion',
    'IgnoreExactCASDocument',
    'IgnoreExactlyOneAffectedRow',
    'IgnoreDocumentReread',
    'IgnoreOwnershipReread',
    'AcknowledgeWithoutCommit',
    'KeepUncommittedDocument',
    'AssumeConsolePreReadIsCAS',
    'AdvanceTopologyRevisionForTag',
    'AdvanceDNSGenerationForTag',
    'DropNeighborTagFromDocument',
    'RetagPeerVPC',
    'OperateUnadvertisedConsole',
    'OperateScopedParticipantConsole',
    'IgnoreOtherActorCapture',
    'IgnoreOtherPaneLease',
    'SkipFreshObservedValue',
    'IgnoreScopeOfPreRead',
    'UseKeyOnlyConsoleRemoval',
    'PublishOnRefusedMutation',
    'AcceptFalseReturn',
    'PublishRetiredResult',
    'ReadbackFromWrongRegion',
    'ReadbackFromOtherVPC',
    'ReadbackFromOtherKey',
    'ReadbackFromWrongOwner',
    'SkipExpectedTagReadback',
    'DisplayDraftAsVerifiedName',
    'UndoCommittedTagOnUnconfirmedUI',
}
REQUIRED_SOURCE_SCOPES['EC2NativeVPCTags'] = {
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_vpc.go',
    'internal/aws/ec2_vpc_tag.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-readonly.jsx',
    'tools/console/src/ec2-vpc-tags-panel.jsx',
    'tools/console/src/ec2-vpc-tags.mjs',
}

# Native subnet tags: selected parent/row, changed-row fence and exact Console receipt.
BASE_MODELS.add('EC2NativeSubnetTags')
BASE_INVARIANTS['EC2NativeSubnetTags'] = {
    'TypeOK',
    'SubnetAndParentFences',
    'SingleDocumentCommit',
    'UnchangedNetworkFrame',
    'ExactNativeTagProjection',
    'ExactSelectedSubnetRequest',
    'ExactSelectedSubnetConfirmation',
    'NoUnconfirmedUndo',
}
REQUIRED_MUTANTS['EC2NativeSubnetTags'] = {
    'IgnoreRegionalSubnetTarget',
    'IgnoreExactSubnetTarget',
    'AllowMismatchedTagAction',
    'AllowVPCGrantForSubnetTag',
    'AllowOtherRegionSubnetGrant',
    'AllowCloudFormationSubnet',
    'IgnoreSubnetOwnershipClaim',
    'IgnoreChildCanonicalCIDR',
    'IgnoreChildCIDRContainment',
    'IgnoreRegionalAZ',
    'AllowMissingNativeParent',
    'AllowForeignOwnedParent',
    'IgnoreParentOwnershipClaim',
    'IgnoreParentCanonicalCIDR',
    'IgnoreDeclaredSubnet',
    'IgnoreDeclaredParent',
    'IgnoreVPCMainSlot',
    'IgnoreParentDNSGeneration',
    'RewriteNoncanonicalSubnetDocument',
    'IgnoreExactPriorSubnetRow',
    'IgnoreCollateralWriteCount',
    'IgnoreExactSubnetReload',
    'AcknowledgeFailedSubnetCommit',
    'RewriteNoOpSubnetTag',
    'AdvanceSubnetRevisionForTag',
    'ChangePublicIPv4Preference',
    'AlterExistingRouteAssociation',
    'InventoryDropsStoredTag',
    'InventWriteOnlyRequirementOnInventory',
    'ShowUnprovedSubnetInventory',
    'PreReadIgnoresParent',
    'PreReadIgnoresCIDR',
    'PreReadIgnoresAZ',
    'ReuseStaleCaptureTag',
    'RunScopedHandoffTagPane',
    'IgnoreSubnetTagCapability',
    'AllowBusyTagPane',
    'SendKeyOnlySubnetConsoleDelete',
    'ReadbackIgnoresRegion',
    'ReadbackIgnoresSubnet',
    'ReadbackIgnoresParent',
    'ReadbackIgnoresCIDR',
    'ReadbackIgnoresAZ',
    'ReadbackIgnoresDuplicateSubnet',
    'ReadbackIgnoresSavedTagValue',
    'AcceptFalseSubnetTagAck',
    'ShowWithoutCommittedSubnetTag',
    'PublishRetiredSubnetSelection',
    'UndoTagAfterFailedConsoleReadback',
}
REQUIRED_SOURCE_SCOPES['EC2NativeSubnetTags'] = {
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_subnet_native.go',
    'internal/aws/ec2_subnet_tag.go',
    'internal/aws/ec2_vpc.go',
    'internal/aws/ec2_vpc_tag.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-native-subnets.mjs',
    'tools/console/src/ec2-subnets-console.jsx',
    'tools/console/src/ec2-vpc-resource-view.jsx',
    'tools/console/src/ec2-vpc-tags-panel.jsx',
}

# Exact native ACL association/default lifecycle and selected readback; no traffic or CreateNetworkAcl token proof.
BASE_MODELS.add('EC2NativeNetworkACLAssociation')
BASE_INVARIANTS['EC2NativeNetworkACLAssociation'] = {
    'TypeOK',
    'ExactSavedDefault',
    'ExactAssociationReceipt',
    'DetachedRuleAndDeleteFence',
    'UnchangedNetworkFrame',
    'ExactStoredACLProjection',
    'ExactSelectedUI',
    'ReadbackDoesNotUndo',
}
REQUIRED_MUTANTS['EC2NativeNetworkACLAssociation'] = {
    'DefaultNotStoredOnNativeCreate',
    'SkipInitialSubnetBinding',
    'EnrollLegacySubnetOnCreate',
    'CommitChildWithoutStoreReceipt',
    'AcceptNativeChildOfStack',
    'EnrollDuringAssociationReplacement',
    'LinkOutsideSelectedVPC',
    'ForgetImmediatePredecessor',
    'IgnoreRequestedACLGrant',
    'IgnoreResolvedSubnetGrant',
    'ResolveOutsideRequestedRegion',
    'RevealMissingOrdinaryIdentity',
    'IgnoreIncompleteCohort',
    'IgnoreOutsideCohortReference',
    'IgnoreAssociationCFNDeclaration',
    'IgnoreAssociationCFNClaim',
    'AcceptSecondPreviousReceipt',
    'ChangeDifferentDestinationOnImmediateReplay',
    'AdvanceSameDestinationGeneration',
    'ReportPreviousInsteadOfCurrent',
    'ReuseReservedNewAssociationID',
    'IgnoreExactPriorAssociationRow',
    'IgnoreExtraAssociationWrite',
    'IgnorePostwriteCohort',
    'ReportUncommittedAssociation',
    'PermitDefaultACLMutation',
    'PermitAttachedACLRuleEdit',
    'DeleteCustomACLWithSavedBinding',
    'AlterPeerNetworkFrame',
    'InventLegacyBindingOnDescribe',
    'InventStackBindingOnDescribe',
    'CallAttachedACLDetached',
    'OmitDefaultTerminalRules',
    'IgnoreUnverifiedAssociationRead',
    'AllowScopedHandoffPane',
    'AllowBackgroundACLWrite',
    'UseCatalogWithoutStoredDefault',
    'UseStaleCatalogAssociation',
    'SkipFreshCurrentAssociation',
    'PublishRetiredAssociation',
    'ReadbackIgnoresVPC',
    'ReadbackIgnoresSubnet',
    'ReadbackIgnoresDestination',
    'ReadbackIgnoresReturnedAssociation',
    'PublishWithoutAcknowledgedWrite',
    'RevertCommitOnUnconfirmedACLRead',
}
REQUIRED_SOURCE_SCOPES['EC2NativeNetworkACLAssociation'] = {
    'internal/aws/cloudformation.go',
    'internal/aws/ec2_network_acl.go',
    'internal/aws/ec2_network_acl_association_query.go',
    'internal/aws/ec2_network_acl_association_state.go',
    'internal/aws/ec2_network_acl_association_store.go',
    'internal/aws/ec2_network_acl_entry.go',
    'internal/aws/ec2_network_acl_readback.go',
    'internal/aws/ec2_network_acl_store.go',
    'internal/aws/ec2_read.go',
    'internal/aws/ec2_subnet_native.go',
    'internal/aws/ec2_vpc.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/ec2-network-acl-inventory.jsx',
    'tools/console/src/ec2-network-acls.mjs',
    'tools/console/src/ec2-subnet-network-acl-panel.jsx',
    'tools/console/src/ec2-subnets-console.jsx',
    'tools/console/src/ec2-vpc-resource-view.jsx',
}


# Local SSO is deliberately separate from management-only Cognito and verifier-only Entra.
BASE_MODELS.add('LocalSAMLManagedSetup')
BASE_INVARIANTS['LocalSAMLManagedSetup'] = {
    'TypeOK',
    'ExplicitManagedOnly',
    'ReadyFromVerifiedSetup',
    'PrivateDescriptor',
    'SeparateManagementAuthority',
    'NativeActionFrame',
    'OriginalClientRequiresAttachment',
    'HostedRequiresAttached',
    'CleanupOnlyOwnedRun',
}
REQUIRED_MUTANTS['LocalSAMLManagedSetup'] = {
    'OrdinaryCreatesManagedState',
    'PublishUnverifiedManagedSetup',
    'ExposeManagedPrivatePath',
    'ManagedStartupContactsCallback',
    'ManagedStartupPrewiresProvider',
    'AcceptBrowserCodeAsOperator',
    'AcceptForwardedManagement',
    'AcceptUntrustedManagementTLS',
    'AcceptSiblingPoolManagement',
    'AcceptMissingManagedActionGrant',
    'ManageFromHostedListener',
    'AttachOtherManagedClient',
    'AttachWithChangedManagedSettings',
    'ResaveImplicitlyBindsManagedClient',
    'AttachReplacesNativeManagedID',
    'HostedCapturesDormantManagedClient',
    'ManagedCleanupKeepsListener',
    'ManagedCleanupRemovesOperatorToken',
}
REQUIRED_SOURCE_SCOPES['LocalSAMLManagedSetup'] = {
    'cmd/simulator/local_identity_transport.go',
    'cmd/simulator/local_saml_setup.go',
    'cmd/simulator/local_saml_trigger.go',
    'cmd/simulator/local_saml_interactive.go',
    'cmd/simulator/main.go',
    'internal/azure/entraidp/interactive.html',
    'internal/azure/entraidp/interactive_view.go',
}

BASE_MODELS.add('LocalSAMLSignout')
BASE_INVARIANTS['LocalSAMLSignout'] = {
    'TypeOK',
    'ExplicitOptIn',
    'PendingBoundToSession',
    'ExactAdmission',
    'FinishedConsumes',
    'RetirementFences',
}
REQUIRED_MUTANTS['LocalSAMLSignout'] = {
    'StartWithWrongLogoutInput',
    'FinishWithoutExactLogoutResponse',
    'KeepSessionAfterCompletion',
}
REQUIRED_SOURCE_SCOPES['LocalSAMLSignout'] = {
    'cmd/simulator/local_identity_transport.go',
    'cmd/simulator/local_saml_setup.go',
    'internal/aws/cognitoidp/federation_config.go',
    'internal/aws/cognitoidp/federation_http.go',
    'internal/aws/cognitoidp/federation_metadata.go',
    'internal/aws/cognitoidp/federation_provider_resave.go',
    'internal/aws/cognitoidp/federation_publisher.go',
    'internal/aws/cognitoidp/hosted_browser.go',
    'internal/aws/cognitoidp/hosted_logout.go',
    'internal/aws/cognitoidp/hosted_profile.go',
    'internal/aws/cognitoidp/hosted_state.go',
    'internal/aws/cognitoidp/pools.go',
    'internal/azure/entraidp/fixture.go',
    'internal/azure/entraidp/interactive.go',
    'internal/azure/entraidp/logout.go',
    'internal/azure/entraidp/saml.go',
    'internal/server/cognito_hosted.go',
}

BASE_MODELS.add('LocalSSOSyntheticLifecycle')
BASE_INVARIANTS['LocalSSOSyntheticLifecycle'] = {
    'TypeOK',
    'ExplicitOnly',
    'ReadyAfterPrivateBootstrap',
    'NoPublicCredentialValues',
    'PinnedPromptOnly',
    'OneShotPerFixture',
    'IssuanceBoundToBrowserAndCode',
    'ExactACSWitness',
    'ACSConsumesPendingAndMarksReplay',
    'BoundSingleExchange',
    'AppRequiresVerifiedCallback',
    'RetiredHasNoLiveState',
}
REQUIRED_MUTANTS['LocalSSOSyntheticLifecycle'] = {
    'PublishByDefault',
    'PublishDuringBootstrap',
    'PublishUnverifiedBootstrap',
    'PublishOperatorListener',
    'HideReadyEndpoints',
    'PublishCodeValue',
    'PromptForUnexpectedRequest',
    'ReuseOneShotCode',
    'AcceptDifferentCode',
    'AcceptDifferentBrowser',
    'OmitReplayReceipt',
    'RetainCognitoPending',
    'KeepAuthorizationCode',
    'SkipTokenExchange',
    'RetainPrivateRunFiles',
    'LeaveListenerOnRetirement',
    'AcceptDifferentSAMLOrigin',
    'AcceptDifferentSigningPin',
    'AcceptOtherRequest',
    'AcceptOtherACSBrowser',
    'GrantWithStaleRegistration',
    'GrantWithUnusablePrincipal',
    'IgnorePKCE',
    'ExchangeForOtherClient',
    'ExchangeForOtherCallback',
    'ExchangeWithoutAppBrowserState',
    'ExchangeExpiredCode',
    'AcceptWrongOIDCNonce',
    'AcceptWrongOIDCIssuerOrAudience',
    'AcceptInvalidAppTokenSignature',
}
REQUIRED_SOURCE_SCOPES['LocalSSOSyntheticLifecycle'] = {
    'cmd/simulator/local_identity_transport.go',
    'cmd/simulator/entra_saml.go',
    'cmd/simulator/local_sso.go',
    'cmd/simulator/local_sso_relying_party.go',
    'cmd/simulator/main.go',
    'go.mod',
    'go.sum',
    'internal/aws/cognitoidp/federation_config.go',
    'internal/aws/cognitoidp/federation_metadata.go',
    'internal/aws/cognitoidp/federation_publisher.go',
    'internal/aws/cognitoidp/hosted_managed_login.go',
    'internal/aws/cognitoidp/hosted_browser.go',
    'internal/aws/cognitoidp/hosted_completion.go',
    'internal/aws/cognitoidp/hosted_profile.go',
    'internal/aws/cognitoidp/hosted_saml.go',
    'internal/aws/cognitoidp/hosted_state.go',
    'internal/aws/cognitoidp/hosted_trigger.go',
    'internal/azure/entraidp/directory.go',
    'internal/azure/entraidp/fixture.go',
    'internal/azure/entraidp/interactive.go',
    'internal/azure/entraidp/saml.go',
    'internal/server/cognito_hosted.go',
    'internal/server/server.go',
}

BASE_MODELS.add('StoreConnectionLifetime')
BASE_INVARIANTS['StoreConnectionLifetime'] = {
    'TypeOK', 'PeerBackingUnchanged', 'ConnectionTurnoverPreserves',
    'CancelDiscardsStaged', 'DisposedBackingReleased', 'ClosedStoresUnavailable',
    'ConnectionPragmasApplied', 'LiveCommittedData',
}
REQUIRED_MUTANTS['StoreConnectionLifetime'] = {
    'ConnectionOwnsBacking', 'CanceledWriteCommitted', 'CanceledStageRetained',
    'SharedStoreBacking', 'DisposedBackingRetained', 'ReconnectClosedStore',
    'MissingReconnectPragmas',
}
REQUIRED_SOURCE_SCOPES['StoreConnectionLifetime'] = {
    'internal/core/store.go', 'internal/core/store_connection_test.go',
}

BASE_MODELS.add('CloudControlParameterRequest')
BASE_INVARIANTS['CloudControlParameterRequest'] = {
    'TypeOK',
    'Admission',
    'DurableToken',
    'PendingInvisible',
    'RecoveryFrame',
    'PeerIsolation',
    'NativeEffect',
    'TerminalResult',
    'IdempotentReply',
    'ReadBoundary',
    'ProgressBoundary',
    'WriteOnlyDescription',
}
REQUIRED_MUTANTS['CloudControlParameterRequest'] = {
    'SkipControlAdmission',
    'SkipNativeAdmission',
    'PublishFailedSubmission',
    'ForgetPendingToken',
    'LosePendingAfterRestart',
    'PublishRowDuringCommitFailure',
    'CloseEventDuringCommitFailure',
    'SkipWorkerRetry',
    'RunWithoutCurrentControl',
    'RunWithoutCurrentNative',
    'AdoptStackOwnedResource',
    'IgnoreResourceExistence',
    'RunCanceledIntent',
    'AcceptForeignCancellation',
    'PublishFirstPatchBeforeFailedTest',
    'PublishPeerResource',
    'LoseSuccessfulRow',
    'LoseTerminalReceipt',
    'IncrementVersionTwice',
    'ReturnConflictingClientToken',
    'IssueAnotherRequestToken',
    'ReadValueWithoutNativeGrant',
    'ShowOtherPrincipalsRequest',
    'ShowOtherRegionsRequest',
    'ShowOtherTeamsRequest',
    'DiscloseWriteOnlyDescription',
}
REQUIRED_SOURCE_SCOPES['CloudControlParameterRequest'] = {
    'internal/aws/catalog/cloudcontrol.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/cloudcontrol_api.go',
    'internal/aws/cloudcontrol_parameter.go',
    'internal/aws/cloudcontrol_requests.go',
    'internal/aws/parameters.go',
    'internal/aws/ssm.go',
    'internal/server/server.go',
    'tools/console/src/catalog.jsx',
    'tools/console/src/cloud-control.jsx',
    'internal/aws/catalog/models/cloudcontrol.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/server/web/app.js',
}

BASE_MODELS.add('CrossSiteNetworkMutation')
BASE_INVARIANTS['CrossSiteNetworkMutation'] = {
    'TypeOK', 'StageAdmission', 'StagedInvisible',
    'PeerIsolated', 'DiscardUnchanged', 'CommittedTogether',
    'ReplyMatchesReceipt',
}
REQUIRED_MUTANTS['CrossSiteNetworkMutation'] = {
    'IgnoreOwner', 'IgnoreProject', 'ExposeStagedDomain',
    'TouchPeer', 'PublishValidation', 'PublishInterrupted',
    'LoseReceipt', 'LoseOperation', 'DeleteRetryNeedsLiveTarget',
    'ReturnConflictingReceipt',
}
REQUIRED_SOURCE_SCOPES['CrossSiteNetworkMutation'] = {
    'internal/gcp/catalog/apis_compute.go', 'internal/gcp/catalog/engine.go', 'internal/gcp/catalog/semantics.go',
    'internal/gcp/catalog/spec.go',
}

BASE_MODELS.add('FirehoseS3Delivery')
BASE_INVARIANTS['FirehoseS3Delivery'] = {
    'TypeOK', 'Admission', 'BufferedOrder',
    'PeerIsolation', 'FirstVisible', 'FailureFrame',
    'ExactInternalRetry', 'GenerationBound', 'ProducerReplay',
    'Retirement', 'MixedRetention',
}
REQUIRED_MUTANTS['FirehoseS3Delivery'] = {
    'AdmitLegacy', 'AdmitUntrusted', 'AdmitWrongRegion',
    'AdmitPassDeny', 'AdmitS3Deny', 'AdmitNewRole',
    'AdmitNewBucket', 'AcceptUnauthorizedProducer', 'ReverseAppend',
    'SkipPeerIsolation', 'IgnoreTimerFlush', 'IgnoreSizeFlush',
    'IgnoreImmediateFlush', 'DeliverOnRevoke', 'DeliverOnReplaceRole',
    'DeliverOnReplaceBucket', 'PublishOnCancel', 'PublishOnFailS3',
    'FailToClearAcceptedRecords', 'PrematureReceipt', 'AggregatePeerBytes',
    'LoseRestartQueue', 'RetryDuplicatesDeliveredBatch', 'ReplaceRoleInRetry',
    'ReplaceBucketInRetry', 'DeduplicateExplicitProducerRetry', 'KeepExpiredQueue',
    'DeleteOutputWithStream', 'RollbackExpiryOnDeniedDelivery', 'ExpireYoungerTogether',
}
REQUIRED_SOURCE_SCOPES['FirehoseS3Delivery'] = {
    'cmd/simulator/main.go', 'internal/aws/catalog/engine.go', 'internal/aws/catalog/firehose_delivery.go',
    'internal/aws/catalog/semantics.go', 'internal/aws/catalog/services_data.go', 'internal/aws/firehose_delivery.go', 'internal/aws/s3_versions.go',
    'internal/aws/iam_roles.go', 'internal/server/sakura_provider.go', 'internal/server/server.go',
    'tools/console/src/firehose-records.jsx',
}

BASE_MODELS.add('CloudTraceObservations')
BASE_INVARIANTS['CloudTraceObservations'] = {
    'TypeOK', 'FirstPageOrdered', 'PendingInvisible', 'AdmitEligible', 'CallerBound',
    'ValidBatchOnly', 'ProjectBound', 'PeerUnchanged', 'AllObservationsCommitted',
    'RollbackUnchanged', 'GetCurrent', 'NextBound', 'NextStableKey', 'NextStableBody',
}
REQUIRED_MUTANTS['CloudTraceObservations'] = {
    'ArrivalOrderedPage', 'ExposePendingPrefix', 'RejectValidRepeat', 'AdmitWrongOwner',
    'AdmitWrongProject', 'SkipFinalValidation', 'CountOnlyFirstObservation',
    'ShareCommitWithPeer', 'CommitPrefix', 'CoalesceIdenticalObservations',
    'CancelPublishesPrefix', 'RefusalPublishesPrefix', 'GetUsesCursorHighWater',
    'GetDropsRepeatedSpans', 'AllowPeerContinuation', 'AcceptForeignCursor',
    'ReuseCursorForOtherView', 'IncludeNewTraceOnNextPage', 'RepeatLastTraceOnNextPage',
    'ProjectCurrentSpanBodies', 'ExposeMinimalSpanBodies',
}
REQUIRED_SOURCE_SCOPES['CloudTraceObservations'] = {
    'internal/gcp/trace/store.go', 'internal/gcp/trace/model.go', 'internal/gcp/trace/http.go',
    'internal/server/cloud_storage.go', 'internal/gcp/internal/jsonwire/unicode.go',
}


# Fixed checks for locally stored customer cases and staged attachments.
BASE_MODELS.add('SupportCaseLifecycle')
BASE_INVARIANTS['SupportCaseLifecycle'] = {
    'TypeOK',
    'PeerFrame',
    'StageContract',
    'SubmissionContract',
    'ResolutionContract',
    'ReadProjection',
    'RestartAndClock',
}
REQUIRED_SOURCE_SCOPES['SupportCaseLifecycle'] = {
    'internal/aws/s3.go',
    'internal/aws/ssm.go',
    'internal/aws/support_gateway.go',
    'internal/aws/supportcases/mutate.go',
    'internal/aws/supportcases/read.go',
    'internal/aws/supportcases/store.go',
    'internal/server/server.go',
}
SUPPORT_CASE_CONTROLS = [
    ('ExtendExpiryOnAppend', '!.expires = IF new THEN minute + 60 ELSE @', '!.expires = minute + 60', 'StageContract'),
    ('ShortenOriginalHour', '!.expires = IF new THEN minute + 60 ELSE @', '!.expires = IF new THEN minute + 59 ELSE @', 'StageContract'),
    ('AppendAtExpiry', 'eligible == IF new THEN db.expires = 0 ELSE Live', 'eligible == IF new THEN db.expires = 0 ELSE db.expires > 0 /\\ minute <= db.expires', 'StageContract'),
    ('AllowFourthFile', 'valid == eligible /\\ db.staged + batch <= 3', 'valid == eligible /\\ db.staged + batch <= 4', 'StageContract'),
    ('AppendLostFiles', '!.staged = @ + batch, !.expires', '!.staged = batch, !.expires', 'StageContract'),
    ('StageAfterCancellation', 'success == Authorized(g) /\\ valid /\\ Commit(g)', 'success == Authorized(g) /\\ valid /\\ (Commit(g) \\/ g = "cancel")', 'StageContract'),
    ('PersistFirstFileOfInvalidBatch', 'IF success THEN written ELSE db', 'IF success THEN written ELSE IF valid /\\ batch = 2 /\\ g = "late invalid" THEN [db EXCEPT !.staged = @ + 1] ELSE db', 'StageContract'),
    ('CreateWithoutInitialBody', '!.messages = Append(@,Body(text,count))', '!.messages = IF creating THEN @ ELSE Append(@,Body(text,count))', 'SubmissionContract'),
    ('DuplicateInitialMessage', '!.messages = Append(@,Body(text,count))', '!.messages = IF creating THEN <<Body(text,count),Body(text,count)>> ELSE Append(@,Body(text,count))', 'SubmissionContract'),
    ('ReplaceInitialWithReply', '!.messages = Append(@,Body(text,count))', '!.messages = IF creating THEN Append(@,Body(text,count)) ELSE <<Body(text,count)>>', 'SubmissionContract'),
    ('DropCommittedFile', 'count == IF setID = "none" THEN 0 ELSE db.staged', 'count == 0', 'SubmissionContract'),
    ('AcceptExpiredAttachment', 'validSet == setID = "none" \\/ (setID = "local" /\\ Live)', 'validSet == setID = "none" \\/ (setID = "local" /\\ db.expires > 0 /\\ minute <= db.expires)', 'SubmissionContract'),
    ('AcceptMissingAttachmentSet', 'validSet == setID = "none" \\/', 'validSet == setID \\in {"none","missing"} \\/', 'SubmissionContract'),
    ('AcceptPeerAttachmentSet', 'validSet == setID = "none" \\/', 'validSet == setID \\in {"none","foreign"} \\/', 'SubmissionContract'),
    ('CreateCaseAfterDenial', 'success == Authorized(g) /\\ validCase /\\ validSet /\\ Commit(g)', 'success == (Authorized(g) \\/ (creating /\\ g = "denied")) /\\ validCase /\\ validSet /\\ Commit(g)', 'SubmissionContract'),
    ('ReplyAfterResolve', 'validCase == IF creating THEN db.status = "absent" ELSE db.status = "opened"', 'validCase == IF creating THEN db.status = "absent" ELSE db.status # "absent"', 'SubmissionContract'),
    ('ReplyThroughForeignScope', 'success == Authorized(g) /\\ validCase /\\ validSet /\\ Commit(g)', 'success == (Authorized(g) \\/ (~creating /\\ g = "foreign")) /\\ validCase /\\ validSet /\\ Commit(g)', 'SubmissionContract'),
    ('CreateSurvivesLateAttachmentFailure', 'IF success THEN changed ELSE db', 'IF success THEN changed ELSE IF creating /\\ validCase /\\ setID = "local" /\\ Live /\\ g = "late invalid" THEN [db EXCEPT !.status = "opened"] ELSE db', 'SubmissionContract'),
    ('ReplySurvivesLateAttachmentFailure', 'IF success THEN changed ELSE db', 'IF success THEN changed ELSE IF ~creating /\\ validCase /\\ setID = "local" /\\ Live /\\ g = "late invalid" THEN [db EXCEPT !.messages = Append(@,Body("reply",0))] ELSE db', 'SubmissionContract'),
    ('CommitCancelledSubmission', 'IF success THEN changed ELSE db', 'IF success \\/ (validCase /\\ validSet /\\ g = "cancel") THEN changed ELSE db', 'SubmissionContract'),
    ('CommitFailedSubmission', 'IF success THEN changed ELSE db', 'IF success \\/ (validCase /\\ validSet /\\ g = "fault") THEN changed ELSE db', 'SubmissionContract'),
    ('ResolveMissingCase', 'success == Authorized(g) /\\ db.status # "absent" /\\ Commit(g)', 'success == Authorized(g) /\\ Commit(g)', 'ResolutionContract'),
    ('ResolveAfterDenial', 'success == Authorized(g) /\\ db.status # "absent" /\\ Commit(g)', 'success == (Authorized(g) \\/ g = "denied") /\\ db.status # "absent" /\\ Commit(g)', 'ResolutionContract'),
    ('ResolveDropsCommunications', 'updated == [Clean EXCEPT !.status = "resolved"]', 'updated == [Clean EXCEPT !.status = "resolved", !.messages = <<>>]', 'ResolutionContract'),
    ('ResolveForgesAgentReply', 'updated == [Clean EXCEPT !.status = "resolved"]', 'updated == [Clean EXCEPT !.status = "resolved", !.messages = Append(@,Body("agent",0))]', 'ResolutionContract'),
    ('ResolveMutatesPeer', 'updated == [Clean EXCEPT !.status = "resolved"]', 'updated == [Clean EXCEPT !.status = "resolved", !.peer.status = "resolved"]', 'PeerFrame'),
    ('FailedUploadMutatesPeer', 'IF success THEN written ELSE db', 'IF success THEN written ELSE IF g = "fault" /\\ valid THEN [db EXCEPT !.peer.staging = 0] ELSE db', 'PeerFrame'),
    ('ExposeResolvedByDefault', '(flag /\\ db.status = "resolved")', 'db.status = "resolved"', 'ReadProjection'),
    ('HideExplicitResolved', '(flag /\\ db.status = "resolved")', 'FALSE', 'ReadProjection'),
    ('IncludeSuppressedCommunications', 'IF shown /\\ op \\in {"cases","messages"} THEN history', 'IF shown /\\ op \\in {"cases","summary","messages"} THEN history', 'ReadProjection'),
    ('SuppressDefaultCommunications', 'IF shown /\\ op \\in {"cases","messages"} THEN history', 'IF shown /\\ op = "messages" THEN history', 'ReadProjection'),
    ('DiscloseAttachmentWithoutPermission', 'canRead == Authorized(g)', 'canRead == Authorized(g) \\/ (op = "file" /\\ g = "denied")', 'ReadProjection'),
    ('DisclosePeerCase', 'canRead == Authorized(g)', 'canRead == Authorized(g) \\/ (op \\in {"cases","summary"} /\\ present /\\ g = "foreign")', 'ReadProjection'),
    ('LoadFileFromExpiredSet', 'file |-> IF op = "file" THEN db.messages[slot].files[ownFile] ELSE 0', 'file |-> IF op = "file" /\\ Live THEN db.messages[slot].files[ownFile] ELSE 0', 'ReadProjection'),
    ('ReadMutatesStoredMessages', "/\\ db' = db\n    /\\ last' = Mark(op,g,db", '/\\ db\' = IF op = "messages" /\\ present THEN [db EXCEPT !.messages = <<>>] ELSE db\n    /\\ last\' = Mark(op,g,db', 'ReadProjection'),
    ('RestartDropsAttachedMessage', "Restart ==\n /\\ db' = db", "Restart ==\n /\\ db' = (IF \\E i \\in 1..Len(db.messages): Len(db.messages[i].files) > 0 THEN [db EXCEPT !.messages = <<>>] ELSE db)", 'RestartAndClock'),
    ('RestartExtendsDeadline', "Restart ==\n /\\ db' = db", "Restart ==\n /\\ db' = (IF Live THEN [db EXCEPT !.expires = minute + 60] ELSE db)", 'RestartAndClock'),
]
REQUIRED_MUTANTS['SupportCaseLifecycle'] = {entry[0] for entry in SUPPORT_CASE_CONTROLS}



BASE_MODELS.add('CodeCommitGitReferences')
BASE_INVARIANTS['CodeCommitGitReferences'] = {
    'AtomicVisibility',
    'CASExpectedParent',
    'DefaultBranchCorrect',
    'ForkIsolation',
    'HistoryRetained',
    'LegacyMetadataPreserved',
    'LifetimeIsolation',
    'PeerFrame',
    'ReadExact',
    'ReferenceIntegrity',
    'TypeOK',
}
REQUIRED_MUTANTS['CodeCommitGitReferences'] = {
    'AcceptOldLifetimeAdvance',
    'AcceptOldLifetimeFirst',
    'AdoptForeignCommit',
    'CancelPublishes',
    'DeniedPublishes',
    'DropHistoricalCommits',
    'ExposeStagedObjects',
    'FailurePublishes',
    'ForkChangesDefault',
    'ForkMovesExistingTip',
    'MutatePeerReference',
    'PartialObjectPublication',
    'ReadLatestInsteadOfHistory',
    'ReadStagedObject',
    'ReplaceLegacyMetadata',
    'SameARNHistoryAdoption',
    'StaleParentOverwrite',
    'WrongFirstDefault',
}
REQUIRED_SOURCE_SCOPES['CodeCommitGitReferences'] = {
    'internal/aws/catalog/codecommit_content.go',
    'internal/aws/catalog/codecommit_objects.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_compute.go',
}


BASE_MODELS.add('CodeCommitConsoleIntent')
BASE_INVARIANTS['CodeCommitConsoleIntent'] = {
    'Acknowledged',
    'ChoiceAndParent',
    'ConflictKeepsEdit',
    'CurrentIsObservation',
    'NoReplay',
    'PhysicalAdmission',
    'RecoveryCompletes',
    'RecoveryEvidence',
    'SavedWhenVerified',
    'TypeOK',
    'UnknownLock',
}
REQUIRED_MUTANTS['CodeCommitConsoleIntent'] = {
    'AcceptMalformedAck',
    'AcceptRetiredRecovery',
    'AttributeAppliedLossToThisCommand',
    'AutomaticallyReplayLostWrite',
    'ClaimMissingResponseIsSuccess',
    'ClearOnUnavailableRead',
    'CreditCurrentReadToPreviousWrite',
    'DiscardDraftOnConflict',
    'DropObservedParentOnUpdate',
    'EditDetachedHistory',
    'FailToRecognizeExhaustedBranchAbsence',
    'ForkCurrentTipInsteadOfInspectedCommit',
    'IgnoreChangedScopeAtRecoveryEnd',
    'IgnoreChangedScopeAtRecoveryStart',
    'IgnoreObservedBranchMovement',
    'InferAbsenceFromPartialList',
    'InferEmptyFromIncompletePage',
    'LeaveVerifiedMissingFileLocked',
    'LockAfterVerifiedReadback',
    'ObserveUnrelatedBranch',
    'ObserveUnrelatedFilePath',
    'PublishAfterFinalScopeChanged',
    'RecoverPutFromBranchOnly',
    'ResendDuringSuccessfulRecovery',
    'RetainObsoleteDraftAfterRecovery',
    'SendAfterPreflightAbort',
    'SendAfterRepositoryReplacement',
    'SendParentOnFirstCommit',
    'TreatLostResponseAsDefinitiveFailure',
    'TrustMismatchedTreeOrParent',
    'TrustWrongStoredFile',
    'WriteAnotherBranch',
}
REQUIRED_SOURCE_SCOPES['CodeCommitConsoleIntent'] = {
    'internal/server/web/app.js',
    'tools/console/src/catalog.jsx',
    'tools/console/src/codecommit-content.jsx',
    'tools/console/src/codecommit-content.mjs',
}


# Independent local CloudFront delivery and invalidation controls. Keep these
# literal sets separate from the mutable model registry they protect.
BASE_MODELS.add('CloudFrontLocalCache')
BASE_INVARIANTS['CloudFrontLocalCache'] = {
    'TypeOK', 'FreshJointAuthority', 'ExactHitIdentity', 'MissReadsOrigin',
    'FailureRollsBack', 'RefusalUnchanged', 'StaleETagUnchanged',
    'UpdateClearsCache', 'InvalidationClearsCache', 'RestartPreserves', 'PeerUnchanged',
}
REQUIRED_MUTANTS['CloudFrontLocalCache'] = {
    'MissingObjectGrant', 'MissingDistributionGrant', 'WrongOriginLifetime',
    'CrossActorHit', 'ExpiredHit', 'IgnoreETag', 'UpdateRetainsCache',
    'InvalidationRetainsCache', 'FailedInvalidationEvicts',
}
REQUIRED_SOURCE_SCOPES['CloudFrontLocalCache'] = {
    'internal/aws/cloudfront_distribution.go', 'internal/aws/cloudfront_distribution_store.go',
    'internal/aws/cloudfront_distribution_http.go', 'internal/aws/cloudfront_distribution_list.go',
    'internal/aws/cloudfront_vpc_origin.go', 'internal/aws/ssm.go', 'internal/server/server.go',
    'internal/aws/cloudfront_distribution_interrupt_test.go',
}

BASE_MODELS.add('CloudFrontConsoleEpoch')
BASE_INVARIANTS['CloudFrontConsoleEpoch'] = {'StableUnknownCaller', 'ProtectedDownload', 'CurrentReceipt', 'TypeOK', 'OneCurrentWrite', 'ExplicitWriteConfirmation', 'CurrentContent', 'AcknowledgedReceipt'}
REQUIRED_MUTANTS['CloudFrontConsoleEpoch'] = {'UnconfirmedWrite', 'PublishOldRead', 'RetainOldContent', 'ReplayDifferentCaller', 'OldReadUnlocksWrite', 'FreshCallerWhileUnknown', 'UnknownAcknowledged', 'UnsafeContent', 'PublishOldReceipt'}
REQUIRED_SOURCE_SCOPES['CloudFrontConsoleEpoch'] = {'internal/aws/cloudfront_distribution_http.go', 'tools/console/src/cloudfront-local.jsx', 'tools/console/src/cloudfront-local.mjs', 'internal/server/web/app.js', 'tools/console/src/console-navigation.mjs', 'tools/console/src/main.jsx'}
REQUIRED_SOURCE_SCOPES['CloudFrontConsoleEpoch'].add('tools/console/src/console-home.jsx')


# Native B2BI quota discovery uses a computed read projection, not stored CRUD.
BASE_MODELS.add('ServiceQuotaDiscovery')
BASE_INVARIANTS['ServiceQuotaDiscovery'] = {'TypeOK', 'RestartPreservesFrame', 'ReadPreservesFrame', 'PeerPreserved', 'ReadProjectionCorrect'}
REQUIRED_MUTANTS['ServiceQuotaDiscovery'] = {'AppliedUsesPublishedDefault', 'AppliedGetRequiresWildcard', 'ResourceLevelIgnored', 'PeerCapacityReturned', 'UnavailableRegionAdvertised', 'UnknownServiceProjected', 'UnknownQuotaProjected', 'SingleRowInventsCursor', 'ReadChangesSelectedUsage', 'ReadChangesPeerUsage', 'AppliedReportsRemaining', 'ForeignTokenAccepted', 'DefaultUsesApplied', 'WildcardReadsUseQuotaARN', 'DefaultInventsQuotaARN', 'UnrelatedActionAllowed', 'ExplicitDenyIgnored', 'AbsentBindingFallsBackToDefault'}
REQUIRED_SOURCE_SCOPES['ServiceQuotaDiscovery'] = {'internal/aws/catalog/engine.go', 'internal/aws/catalog/services_business.go', 'internal/aws/catalog/semantics.go', 'internal/aws/catalog/service_quotas.go'}


BASE_MODELS.add('ServiceQuotaRequests')
BASE_INVARIANTS['ServiceQuotaRequests'] = {
    'TypeOK',
    'Admissions',
    'CommitFrame',
    'StoredFields',
    'Capacity',
    'Visibility',
    'Lookup',
    'PageScope',
    'PrivateStage',
    'ContenderFrame',
    'RestartFrame',
}
REQUIRED_MUTANTS['ServiceQuotaRequests'] = {
    'AdmitDenied',
    'AdmitNonIncrease',
    'AdmitOversize',
    'AdmitWrongLevel',
    'AdmitUnsupportedScope',
    'AllowAnotherPending',
    'RefuseIndependentRegion',
    'RefuseOtherTeamDueToPeer',
    'CountOnlyThisRegion',
    'CountBothTeamDatabases',
    'MissAQueuedPendingWinner',
    'RejectContenderAfterRollback',
    'RivalErasesPrivateStage',
    'PublishSpeculativeData',
    'KeepCanceledRequest',
    'KeepTimedOutRequest',
    'KeepFaultedRequest',
    'KeepMismatchedReadback',
    'KeepFailedCommit',
    'LoseCommittedButUnacknowledged',
    'AcknowledgeWithoutRow',
    'ReportIdAfterLostReply',
    'KeepPrivateRowAfterCancellation',
    'DeletePeerHistoryWhenCommitting',
    'RaiseAppliedQuotaOnRequest',
    'RequestConsumesProfileSlot',
    'TurnFalseIntoPending',
    'ApproveOmitted',
    'CreateSyntheticSupportCase',
    'StoreWrongApplicant',
    'StoreAppliedInsteadOfDesired',
    'ReturnAnotherTeamId',
    'ReturnOnlyAvailableSlots',
    'BlockLastProfileSlot',
    'CannotReuseReleasedProfile',
    'OtherScopeGet',
    'AgeOutDirectRequest',
    'DiscloseDeniedLookup',
    'ListOlderThanNinetyDays',
    'DropAtCurrentInstant',
    'ReturnOldestFirst',
    'DropExactNinetiethDay',
    'AgeOutByQuota',
    'LeakFutureGeneralAfterClockRollback',
    'DropFutureByQuotaAfterClockRollback',
    'HideFutureExactLookupAfterClockRollback',
    'ListPeerRegion',
    'ListOtherDatabase',
    'IgnoreTerminalFilter',
    'IgnorePendingFilter',
    'ReportUnobservedApproval',
    'ReportResourceScopedQuota',
    'ReportOtherServiceQuota',
    'IgnoreListAuthority',
    'ContinueWithoutFreshAuthority',
    'AcceptOtherScopeCursor',
    'AcceptOtherActorCursor',
    'AcceptOtherOperationCursor',
    'AcceptChangedFilterCursor',
    'AcceptPriorProcessCursor',
    'AcceptBadToken',
    'RepeatBoundaryRow',
    'UseTimestampInCursor',
    'EmitLastPageCursor',
    'LoseRealContinuation',
    'DiscardHistoryOnReopen',
    'RetainCursorAuthorityOnRestart',
    'PruneByGeneralAgeOnRead',
    'RequireWildcardForRequest',
    'RequireWildcardForByquota',
    'UseNamedQuotaForGeneral',
    'UseNamedQuotaForGet',
    'AdmitOtherQuotaARN',
    'OverrideExplicitRequestDeny',
    'AcceptNamedGrantOnGenericContinuation',
}
REQUIRED_SOURCE_SCOPES['ServiceQuotaRequests'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/service-quotas.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/service_quota_requests.go',
    'internal/aws/catalog/service_quotas.go',
}


BASE_MODELS.add('ServiceQuotaRequestConsole')
BASE_INVARIANTS['ServiceQuotaRequestConsole'] = {
    'SingleIntent',
    'NoAutomaticWrite',
    'NativeFrame',
    'SavedExactlyOnce',
    'Acknowledgement',
    'FreshRecovery',
    'ObservedOnly',
    'SeparateIntent',
    'RetiredRead',
    'ScopeCleared',
    'BlockedRetry',
    'FreshCapacity',
    'VisibleLookup',
    'VisibleMount',
}
REQUIRED_MUTANTS['ServiceQuotaRequestConsole'] = {
    'SubmitUnknownAgain',
    'SendWithoutAppliedCapacity',
    'SubmitWithWrongPrincipal',
    'SendFromWrongMountedGeneration',
    'CommitToAnotherRegion',
    'CollapseTwoTerminalIDs',
    'RepeatPendingAfterSeparateIntent',
    'LoseEarlierSameAmountHolder',
    'AcknowledgeAnUnstoredRow',
    'TreatSavedTransportLossAsConfirmed',
    'TreatUnknownLossAsRefusal',
    'TreatDefinitiveRefusalAsUnknown',
    'ConfirmBadBody',
    'ConfirmWrongAmount',
    'ConfirmWrongStatus',
    'ConfirmWrongArn',
    'BindOldIdenticalRowToLostSubmit',
    'PublishRetiredAckAcrossScope',
    'PublishOldUnknownAcrossRemount',
    'KeepArmedWhileNewRecoveryBegins',
    'KeepArmedAcrossCapacityClear',
    'ArmFromOrdinaryByQuota',
    'ArmFromGeneral',
    'ArmFromFiltered',
    'ArmFromResource',
    'ArmFromNext',
    'ArmFromAuto',
    'ArmFromInspect',
    'ArmFromCapacity',
    'ArmAfterDenied',
    'ArmAfterFailed',
    'ArmAfterWrongOwner',
    'ArmAfterMalformed',
    'RetainArmAfterPermissionLoss',
    'InferFromCurrentMatchingAmount',
    'GroupReadShowsPeerRow',
    'PermitEvenWhenExplicitReadFailed',
    'SeparateClickSendsAgain',
    'RecoverySilentlyResends',
    'BackfillCaseDuringRecovery',
    'TreatSavedHistoryAsConfirmedOutcome',
    'BlindRetryAfterLostAck',
    'ReleaseOnBlockedClick',
    'CarryUnknownAcrossNewMount',
    'SameTileRetiredSuccessArmsNewMount',
    'StaleDenialErasesNewlyArmedView',
    'RetainAppliedCapacityAfter403',
    'ReopenEditorWithoutFreshCapacity',
    'DisplayFirstPageAsRealContinuation',
    'KeepPriorLookupAfterNativeDenial',
    'GuessLostLookupFromHistory',
    'ShowQuotaInHiddenView',
    'ReturningToViewInheritsOldPermit',
}
REQUIRED_SOURCE_SCOPES['ServiceQuotaRequestConsole'] = {
    'tools/console/src/catalog.jsx',
    'tools/console/src/main.jsx',
    'tools/console/src/service-quotas.jsx',
    'tools/console/src/service-quotas.mjs',
    'internal/server/web/app.js',
}


# Pin the KMS effective-grant controls independently of the editable registry.
BASE_MODELS.add('KMSRoleGrantLifecycle')
BASE_INVARIANTS['KMSRoleGrantLifecycle'] = {
    'TypeOK',
    'ManagementAuthorized',
    'CreateRequiresEnabled',
    'GrantToLiveRole',
    'PermittedManagementWorks',
    'GrantWriteFrame',
    'VerifiedDescribe',
    'ExplicitDenyWins',
    'DirectOrBoundGrant',
    'PermittedDescribeWorks',
    'RestartFrame',
}
REQUIRED_SOURCE_SCOPES['KMSRoleGrantLifecycle'] = {
    'internal/aws/kms_dispatch.go',
    'internal/aws/kms_grants.go',
    'internal/aws/kms_http.go',
    'internal/aws/kms_store.go',
    'internal/aws/sts_credentials.go',
    'internal/aws/sts_signature.go',
    'internal/server/access_sdk.go',
}
KMS_ROLE_GRANT_CONTROLS = [
    ('SkipManagementIAM', 'authorized == manager = "allowed"', 'authorized == TRUE', 'ManagementAuthorized'),
    ('CreateOnDisabledKey', 'canCreate == rolePresent /\\ k \\in enabled /\\ grants[k] = 0', 'canCreate == rolePresent /\\ grants[k] = 0', 'CreateRequiresEnabled'),
    ('CreateForMissingRole', 'canCreate == rolePresent /\\ k \\in enabled /\\ grants[k] = 0', 'canCreate == k \\in enabled /\\ grants[k] = 0', 'GrantToLiveRole'),
    ('UseDeletedRole', 'sessionOK == rolePresent /\\ session # 0 /\\ session = generation', 'sessionOK == session # 0 /\\ session = generation', 'VerifiedDescribe'),
    ('RejectDisabledRevocation', 'canRevoke == grants[k] # 0', 'canRevoke == grants[k] # 0 /\\ k \\in enabled', 'PermittedManagementWorks'),
    ('RejectDisabledList', '[] op = "revoke" -> canRevoke\n                                   [] OTHER -> TRUE', '[] op = "revoke" -> canRevoke\n                                   [] OTHER -> k \\in enabled', 'PermittedManagementWorks'),
    ('CreateWithWrongGeneration', 'op = "create" -> [grants EXCEPT ![k] = generation]', 'op = "create" -> [grants EXCEPT ![k] = 1]', 'GrantWriteFrame'),
    ('RevokeLeavesGrant', 'op = "revoke" -> [grants EXCEPT ![k] = 0]', 'op = "revoke" -> grants', 'GrantWriteFrame'),
    ('RevokeClearsPeer', 'op = "revoke" -> [grants EXCEPT ![k] = 0]', 'op = "revoke" -> Empty', 'GrantWriteFrame'),
    ('RefusalMutatesGrants', 'IF ~success THEN grants', 'IF ~success THEN Empty', 'GrantWriteFrame'),
    ('AcceptUnsignedDescribe', 'signedOK == request = "canonical"', 'signedOK == request \\in {"canonical","unsigned"}', 'VerifiedDescribe'),
    ('AcceptWrongKMSOperation', 'signedOK == request = "canonical"', 'signedOK == request \\in {"canonical","other target"}', 'VerifiedDescribe'),
    ('AcceptPeerScope', 'signedOK == request = "canonical"', 'signedOK == request \\in {"canonical","foreign scope"}', 'VerifiedDescribe'),
    ('AcceptExpiredSession', 'signedOK == request = "canonical"', 'signedOK == request \\in {"canonical","expired"}', 'VerifiedDescribe'),
    ('AcceptStaleSession', 'sessionOK == rolePresent /\\ session # 0 /\\ session = generation', 'sessionOK == rolePresent /\\ session # 0', 'VerifiedDescribe'),
    ('OverrideExplicitDeny', 'success == sessionOK /\\ signedOK /\\ ~denied /\\ (direct \\/ bound)', 'success == sessionOK /\\ signedOK /\\ (direct \\/ bound)', 'ExplicitDenyWins'),
    ('RebindSameRoleName', 'bound == sameRole /\\ grants[k] = generation', 'bound == sameRole /\\ grants[k] # 0', 'DirectOrBoundGrant'),
    ('AllowOtherGrantee', 'bound == sameRole /\\ grants[k] = generation', 'bound == grants[k] = generation', 'DirectOrBoundGrant'),
    ('GrantAuthorizesPeerKey', 'bound == sameRole /\\ grants[k] = generation', 'bound == sameRole /\\ (grants[k] = generation \\/ grants[3-k] = generation)', 'DirectOrBoundGrant'),
    ('IgnoreGrantedPermission', '~denied /\\ (direct \\/ bound)', '~denied /\\ direct', 'PermittedDescribeWorks'),
    ('RequireGrantForDirectPermission', '~denied /\\ (direct \\/ bound)', '~denied /\\ bound', 'PermittedDescribeWorks'),
    ('RestartDeletesGrants', 'LET persisted == grants', 'LET persisted == Empty', 'RestartFrame'),
    ('RestartRetainsSession', 'retainedSession == 0', 'retainedSession == session', 'RestartFrame'),
]
REQUIRED_MUTANTS['KMSRoleGrantLifecycle'] = {entry[0] for entry in KMS_ROLE_GRANT_CONTROLS}


# Fixed scenarios for the single-region scheduled deletion model.
BASE_MODELS.add('KMSScheduledDeletion')
BASE_INVARIANTS['KMSScheduledDeletion'] = {
    'TypeOK',
    'ScheduleContract',
    'CancelContract',
    'ExpiryBoundary',
    'AtomicExpiry',
    'OperationMatrix',
    'RestartPreservesDeadline',
    'TimePreservesStorage',
}
REQUIRED_SOURCE_SCOPES['KMSScheduledDeletion'] = {
    'internal/aws/kms_aliases.go',
    'internal/aws/kms_crypto.go',
    'internal/aws/kms_deletion.go',
    'internal/aws/kms_grants.go',
    'internal/aws/kms_http.go',
    'internal/aws/kms_store.go',
    'internal/aws/kms_types.go',
}
KMS_DELETION_CONTROLS = [
    ('DefaultToMinimum', 'days == IF window = Omitted THEN 30', 'days == IF window = Omitted THEN 7', 'ScheduleContract'),
    ('AcceptSixDays', 'inputOK == days \\in 7..30', 'inputOK == days \\in 6..30', 'ScheduleContract'),
    ('AcceptThirtyOneDays', 'inputOK == days \\in 7..30', 'inputOK == days \\in 7..31', 'ScheduleContract'),
    ('ScheduleWithoutPermission', 'allowed == permitted /\\ inputOK', 'allowed == inputOK', 'ScheduleContract'),
    ('ReschedulePending', 'inputOK /\\ db.state \\in {"Enabled","Disabled"}', 'inputOK /\\ db.state # "Gone"', 'ScheduleContract'),
    ('RefuseDisabledSchedule', 'inputOK /\\ db.state \\in {"Enabled","Disabled"}', 'inputOK /\\ db.state = "Enabled"', 'ScheduleContract'),
    ('UseRelativeDeadline', '!.deadline = day + days', '!.deadline = days', 'ScheduleContract'),
    ('ScheduleAfterFailedWrite', 'IF success THEN written ELSE db', 'IF allowed THEN written ELSE db', 'ScheduleContract'),
    ('CancelWithoutPermission', 'success == permitted /\\ Waiting /\\ ~fault', 'success == Waiting /\\ ~fault', 'CancelContract'),
    ('CancelWithoutPending', 'success == permitted /\\ Waiting /\\ ~fault', 'success == permitted /\\ db.state # "Gone" /\\ ~fault', 'CancelContract'),
    ('AllowCancelAtExpiry', "IN /\\ ~Due\n    /\\ db' = IF success THEN changed ELSE db", "IN /\\ TRUE\n    /\\ db' = IF success THEN changed ELSE db", 'CancelContract'),
    ('CancelEnablesCrypto', 'changed == [db EXCEPT !.state = "Disabled", !.deadline = 0]', 'changed == [db EXCEPT !.state = "Enabled", !.deadline = 0]', 'CancelContract'),
    ('CancelRetainsDeadline', 'changed == [db EXCEPT !.state = "Disabled", !.deadline = 0]', 'changed == [db EXCEPT !.state = "Disabled"]', 'CancelContract'),
    ('CancelDropsExistingGrant', 'changed == [db EXCEPT !.state = "Disabled", !.deadline = 0]', 'changed == [db EXCEPT !.state = "Disabled", !.deadline = 0, !.grant = FALSE]', 'CancelContract'),
    ('CancelAfterFailedWrite', 'IF success THEN changed ELSE db', 'IF permitted /\\ Waiting THEN changed ELSE db', 'CancelContract'),
    ('PurgeBeforeDeadline', 'crossed == Waiting /\\ day >= db.deadline', 'crossed == Waiting /\\ day + 1 >= db.deadline', 'ExpiryBoundary'),
    ('MissDeadlineEquality', 'crossed == Waiting /\\ day >= db.deadline', 'crossed == Waiting /\\ day > db.deadline', 'ExpiryBoundary'),
    ('PurgeCancelledKey', 'crossed == Waiting /\\ day >= db.deadline', 'crossed == (Waiting /\\ day >= db.deadline) \\/ (last.kind = "cancel" /\\ last.ok /\\ db.state = "Disabled")', 'ExpiryBoundary'),
    ('KeepExpiredKey', 'purged == [db EXCEPT !.state = "Gone"', 'purged == [db EXCEPT !.state = "Disabled"', 'AtomicExpiry'),
    ('LeaveKeyMaterial', '!.deadline = 0, !.material = FALSE', '!.deadline = 0, !.material = TRUE', 'AtomicExpiry'),
    ('LeaveGrant', '!.grant = FALSE, !.alias = IF @', '!.grant = TRUE, !.alias = IF @', 'AtomicExpiry'),
    ('LeaveTargetAlias', 'IF @ = "target" THEN "none" ELSE @', '@', 'AtomicExpiry'),
    ('DeleteMovedAlias', 'IF @ = "target" THEN "none" ELSE @', '"none"', 'AtomicExpiry'),
    ('PurgePeerAlias', '!.grant = FALSE, !.alias = IF @', '!.grant = FALSE, !.peerAlias = FALSE, !.alias = IF @', 'AtomicExpiry'),
    ('PurgePeerGrant', '!.grant = FALSE, !.alias = IF @', '!.grant = FALSE, !.peerGrant = FALSE, !.alias = IF @', 'AtomicExpiry'),
    ('PurgePeerKeyMaterial', '!.deadline = 0, !.material = FALSE', '!.deadline = 0, !.material = FALSE, !.peerMaterial = FALSE', 'AtomicExpiry'),
    ('PartialFaultCommit', 'IF commit THEN purged ELSE db', 'IF commit THEN purged ELSE IF crossed THEN [db EXCEPT !.grant = FALSE] ELSE db', 'AtomicExpiry'),
    ('ObserveExpiredMetadata', "IN /\\ ~Due\n    /\\ db' = IF allowed THEN change ELSE db", 'IN /\\ (~Due \\/ op = "read")\n    /\\ db\' = IF allowed THEN change ELSE db', 'OperationMatrix'),
    ('PendingCrypto', 'op = "crypto" -> db.state = "Enabled"', 'op = "crypto" -> db.state \\in {"Enabled","Pending"}', 'OperationMatrix'),
    ('EnablePending', 'op \\in {"enable","disable"} -> stable', 'op \\in {"enable","disable"} -> present', 'OperationMatrix'),
    ('CreateGrantWhilePending', 'op = "createGrant" -> db.state = "Enabled" /\\ ~db.grant', 'op = "createGrant" -> db.state \\in {"Enabled","Pending"} /\\ ~db.grant', 'OperationMatrix'),
    ('DenyPendingSignedDescribe', 'op = "signedDescribe" -> present /\\ db.grant', 'op = "signedDescribe" -> stable /\\ db.grant', 'OperationMatrix'),
    ('DenyPendingRevocation', 'op = "revoke" -> present /\\ db.grant', 'op = "revoke" -> stable /\\ db.grant', 'OperationMatrix'),
    ('DenyMovingAway', 'op = "moveAway" -> db.alias = "target"\n', 'op = "moveAway" -> db.alias = "target" /\\ stable\n', 'OperationMatrix'),
    ('MoveOntoPending', 'OTHER -> db.alias = "peer" /\\ stable', 'OTHER -> db.alias = "peer" /\\ present', 'OperationMatrix'),
    ('CreateAliasWhilePending', 'op = "createAlias" -> db.alias = "none" /\\ stable', 'op = "createAlias" -> db.alias = "none" /\\ present', 'OperationMatrix'),
    ('RestartReplacesDeadline', "Restart ==\n /\\ db' = db", "Restart ==\n /\\ db' = IF Waiting THEN [db EXCEPT !.deadline = day + 7] ELSE db", 'RestartPreservesDeadline'),
    ('RollbackRevivesMissingKey', "/\\ day' = t\n /\\ UNCHANGED db", '/\\ day\' = t\n /\\ db\' = IF t < day /\\ db.state = "Gone" THEN Initial("Disabled") ELSE db', 'TimePreservesStorage'),
]
REQUIRED_MUTANTS['KMSScheduledDeletion'] = {entry[0] for entry in KMS_DELETION_CONTROLS}


BASE_MODELS.add('ALBNativePlacement')
BASE_INVARIANTS['ALBNativePlacement'] = {
    'TypeOK',
    'AdmittedPlacement',
    'CanceledUnchanged',
    'ReopenUnchanged',
    'StageInvisible',
    'LegacyUnbound',
    'ProjectionExact',
    'CompleteReferences',
    'ReferencesExist',
}
REQUIRED_MUTANTS['ALBNativePlacement'] = {
    'IgnoreAvailabilityZone',
    'AcceptForeignSubnetVpc',
    'AcceptForeignGroupVpc',
    'AcceptForeignRegion',
    'AcceptForeignTeam',
    'AcceptStackResource',
    'InventDefaultGroup',
    'AdmitDeletedTarget',
    'PublishDuringStaging',
    'ReverseZoneProjection',
    'WrongVpcProjection',
    'PartialReferences',
    'CanceledPartialReferences',
    'CanceledRowCommitted',
    'DeleteBoundResource',
    'ReleaseBothOwners',
    'AdoptLegacyReferences',
    'ReopenLosesOwnership',
}
REQUIRED_SOURCE_SCOPES['ALBNativePlacement'] = {
    'internal/aws/elb_placement.go',
    'internal/aws/elb_store.go',
    'internal/aws/elb_query.go',
    'internal/aws/ec2_subnet_native.go',
    'internal/aws/ec2_security_groups_native_store.go',
    'internal/server/server.go',
}


BASE_MODELS.add('ALBConsoleWorkflow')
BASE_INVARIANTS['ALBConsoleWorkflow'] = {
    'TypeOK',
    'ReadAdmission',
    'TruthfulHealth',
    'DeniedProjection',
    'ScopeFrame',
    'RetiredWriteFrame',
    'SingleSend',
    'NativeFrame',
    'Acknowledgement',
    'CompleteDetail',
    'BoundReadback',
    'CheckedHealth',
    'ObservedOnly',
    'LinkFrame',
    'PreflightAdmission',
}
REQUIRED_MUTANTS['ALBConsoleWorkflow'] = {
    'ReuseTicketAcrossSource',
    'ReuseTicketAcrossRegion',
    'ReuseTicketAcrossPrincipal',
    'ReuseTicketAcrossSection',
    'ReuseTicketAcrossBalancerSelection',
    'ReuseTicketAcrossGroupSelection',
    'ReuseTicketAcrossMount',
    'PublishRetiredSuccess',
    'EraseFreshResultWithRetiredDenial',
    'PublishDetailWithoutListeners',
    'PublishDetailWithoutGroups',
    'PublishGroupWithoutHealth',
    'PublishWrongARN',
    'DescribeEmptyHealthAsHealthy',
    'DescribeUnhealthyAsHealthy',
    'DescribeDeniedHealthAsHealthy',
    'RestorePageAndMarkerAfterDenial',
    'CarryPreviousRowsAndCursor',
    'CarryUncertainWriteToNewScope',
    'PublishFormerWriteAfterSwitch',
    'SubmitSiblingArn',
    'ChangePathOnRefusal',
    'OverwriteSiblingPath',
    'AcknowledgeWithoutReread',
    'AcceptWrongAckARN',
    'AcceptWrongAckPath',
    'AcceptLostAcknowledgement',
    'TreatDeniedWriteAsUncertain',
    'IgnoreSavedPathMismatch',
    'ReadSiblingGroupAsSaved',
    'SkipDeniedSavedGroup',
    'SkipUnavailableSavedGroup',
    'CertifySavedPathBeforeHealth',
    'AcceptOtherGroupHealth',
    'AcceptDeniedHealth',
    'AcceptUnavailableHealth',
    'PublishEmptyReadbackAsHealthy',
    'ReleaseFromOtherArn',
    'ReleaseFromInventory',
    'ReleaseFromDeniedRefresh',
    'ReleaseFromFailedRefresh',
    'ReleaseFromImplicitRefresh',
    'ClaimLostWriteFromCurrentValue',
    'ReportRequestedPathAfterRefusedLostAck',
    'IgnoreConfirmedGroupAbsence',
    'ResendAfterLostAck',
    'RetryAutomaticallyAfterLostAck',
    'SendAfterDetachment',
    'SendAfterMoveToDifferentBalancer',
    'PreflightWrongGroup',
    'PreflightPermissionLoss',
    'PreflightUnavailable',
    'ConfirmResponseFromChangedParent',
    'ReadReassociatedGroupAsLinked',
    'ExposeMismatchedLinkedRows',
    'ExposeMismatchedGroupDetail',
    'ExposeMovedGroupPathAfterLostAck',
    'KeepDetachedGroupLockedAfterExactRefresh',
    'CallReassociationAConfirmedSave',
    'ChangeRequestedPathWhenMovingListener',
    'IgnoreReassociationToSecondBalancer',
}
REQUIRED_SOURCE_SCOPES['ALBConsoleWorkflow'] = {
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/elb.jsx',
    'tools/console/src/elb.mjs',
    'tools/console/src/main.jsx',
}


BASE_MODELS.add('CloudWatchMetricTransaction')
BASE_INVARIANTS['CloudWatchMetricTransaction'] = {
    'TypeOK', 'StagedInvisible', 'PeerPreserved', 'RepeatedObservationsCount',
    'AtomicAccepted', 'RejectedUnchanged', 'ReadAndRestartPreserve', 'BoundedRows', 'ReadAggregates',
}
REQUIRED_MUTANTS['CloudWatchMetricTransaction'] = {
    'PublishBeforeCommit', 'RetentionDeletesPeer', 'PartialBatchValue', 'CollapseRepeatedObservations',
    'CanceledRetentionCommitted', 'DeniedWriteAdmitted', 'ReadSeesStaged', 'InclusiveEnd',
    'IgnoreIdentity', 'IgnoreUnitFilter', 'UnweightedWindowAverage', 'QuotaIgnored', 'RestartLosesRows',
}
REQUIRED_SOURCE_SCOPES['CloudWatchMetricTransaction'] = {
    'internal/aws/cloudwatchmetrics/store.go', 'internal/aws/cloudwatchmetrics/http.go',
    'internal/aws/cloudwatchmetrics/form.go', 'internal/aws/cloudwatch_metrics_gateway.go',
    'internal/aws/s3.go', 'internal/aws/ssm.go', 'internal/server/server.go',
}


BASE_MODELS.add('SESLocalDomainProof')
BASE_INVARIANTS['SESLocalDomainProof'] = {
    'AbortVisible',
    'DNSWriteFrame',
    'DeleteFrame',
    'FreshGeneration',
    'PeerIdentityFrame',
    'PhysicalZoneCapture',
    'ReadCurrentProof',
    'ReadRestartFrame',
    'RefusalFrame',
    'Rights',
    'TypeOK',
}
REQUIRED_MUTANTS['SESLocalDomainProof'] = {
    'AcceptDuplicateZone',
    'AcceptTwoRecords',
    'AdoptReplacementZone',
    'AlwaysCaptureFirstZone',
    'BorrowOtherRegionSelectors',
    'BorrowPeerDNS',
    'CacheAfterRecordRemoval',
    'CancelCreatesIdentity',
    'CanceledDeleteAcknowledged',
    'CreateAdoptsPeerIdentity',
    'DeleteRemovesDNS',
    'DeniedDeleteChangesState',
    'IgnoreWrongOwner',
    'IgnoreWrongTarget',
    'NamedGrantLists',
    'RecreateReusesTokens',
    'ReissueTokensOnRestart',
}
REQUIRED_SOURCE_SCOPES['SESLocalDomainProof'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/sesv2.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_integration.go',
    'internal/aws/catalog/ses_domain_identity.go',
    'internal/aws/route53_http.go',
    'internal/aws/route53_ses_identity.go',
    'internal/aws/route53_store.go',
    'internal/server/server.go',
}


BASE_MODELS.add('SESLocalMailbox')
BASE_INVARIANTS['SESLocalMailbox'] = {
    'Admission',
    'Capacity',
    'ContentBinding',
    'Deletion',
    'NoFalseAck',
    'Publication',
    'ReadProjection',
    'TypeOK',
    'UnpublishedFrame',
}
REQUIRED_MUTANTS['SESLocalMailbox'] = {
    'AdmitThirdReceipt',
    'AdmitUnprivilegedPurge',
    'AttachPriorIdentifier',
    'DiscardLostSubmission',
    'EchoLostIdentifier',
    'ExposeForeignReceipts',
    'IgnoreAddress',
    'IgnoreDNS',
    'IgnoreSender',
    'IgnoreTemplate',
    'InspectAsSender',
    'InventMissingBytes',
    'InventRejectedDownload',
    'ListWithPendingRow',
    'PublishAtStage',
    'PublishOnCancel',
    'PublishOnVeto',
    'PurgePeerBytes',
    'PurgeSameTeamSibling',
    'ReadPeerContent',
    'ReissueOlderID',
    'RestartDropsEntries',
    'ReturnDifferentBytes',
    'ReturnStagedIdentifier',
    'StoreWrongTemplate',
}
REQUIRED_SOURCE_SCOPES['SESLocalMailbox'] = {
    'internal/aws/catalog/ses_message_wire.go',
    'internal/aws/jsonwire/unicode.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/ses_domain_identity.go',
    'internal/aws/catalog/ses_sink.go',
    'internal/aws/catalog/ses_sink_receipts.go',
    'internal/aws/catalog/ses_template_preview.go',
    'internal/core/policy.go',
    'internal/server/server.go',
    'internal/server/ses_sink.go',
}


BASE_MODELS.add('KinesisVideoRetention')
BASE_INVARIANTS['KinesisVideoRetention'] = {
    'FragmentNumber',
    'FragmentTimecode',
    'PeerRows',
    'RefusedFrame',
    'ReplyKind',
    'RetainedRows',
    'RetentionVersion',
    'ReturnedMedia',
    'TypeOK',
}
REQUIRED_MUTANTS['KinesisVideoRetention'] = {
    'KeepExpiredPeerOnPut',
    'ReapPeerOnRead',
    'AcceptCustomerKeyMedia',
    'AcceptExpiredOrRetiredCursor',
    'AcceptMalformedMedia',
    'AcceptStaleRetention',
    'AcknowledgeFailedCommit',
    'ConsumeNumberOnRefusal',
    'DeletePeerOnRecreate',
    'DiscloseDeniedRead',
    'DropLostCommit',
    'DropRetentionVersion',
    'ExtendExpiredRow',
    'ForgetFragmentTime',
    'HonorForeignCursor',
    'IgnoreDatabaseBudget',
    'IgnoreStreamBudget',
    'IgnoreWriterDeny',
    'InventDurableReceipt',
    'KeepCanceledWrite',
    'KeepFragmentAtExpiry',
    'LeakPeerThroughRead',
    'NumberZeroRetention',
    'ProducerTimeControlsExpiry',
    'PurgeOnInterruptedRetention',
    'ReplayOnReopen',
    'RestartRetentionOnChange',
    'ResumeInclusively',
    'ReuseStreamGeneration',
    'SubstitutePayload',
}
REQUIRED_SOURCE_SCOPES['KinesisVideoRetention'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/kinesisvideo_fragments.go',
    'internal/aws/catalog/kinesisvideo_http.go',
    'internal/aws/catalog/kinesisvideo_media_store_test.go',
    'internal/aws/catalog/kinesisvideo_media_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/kinesisvideo/ebml.go',
    'internal/aws/kinesisvideo/fragment.go',
}


BASE_MODELS.add('KinesisVideoConsole')
BASE_INVARIANTS['KinesisVideoConsole'] = {
    'CancelBoundary',
    'ClearRead',
    'ConfirmedOutcome',
    'ExplicitRecovery',
    'FreshMount',
    'OneCommand',
    'PhysicalSend',
    'ReadProjection',
    'RetiredReply',
    'StoreFrame',
    'TypeOK',
    'UnknownResult',
}
REQUIRED_MUTANTS['KinesisVideoConsole'] = {
    'AcceptDeniedRetentionAfterShort',
    'AcceptForeignEndpoint',
    'AcceptForeignZeroAfterShort',
    'AcceptLateReadIgnoringGeneration',
    'AcceptLateReadIgnoringRegion',
    'AcceptLateReadIgnoringRequestTicket',
    'AcceptLateReadIgnoringStream',
    'AcceptLateReadIgnoringTeam',
    'AcceptPositiveRetentionAfterShort',
    'AdoptPeerRows',
    'AutomaticallyResendOnLostReply',
    'ExposeRowsOnReadDenial',
    'IgnoreContinuation',
    'IssuePutForRetiredDiscovery',
    'KeepCursorDuringRead',
    'KeepPickedFileOnMount',
    'KeepVisibleChunksOnMount',
    'LostReplyInventsReceipt',
    'PartialNumberedAckAsPersistence',
    'PersistThroughPeer',
    'PickWhileUnknown',
    'PostsendCancelDefinitive',
    'PresendCancelCreatesUncertainty',
    'PublishCanceledWriteReceipt',
    'ReadCreditsPriorWrite',
    'RecoverAfterDeniedEarliest',
    'ShortAcknowledgedImmediately',
    'StartSecondCommand',
    'UnlockOnRetiredZeroCheck',
    'WrongPersistedNumber',
    'ZeroReportsDurableReceipt',
}
REQUIRED_SOURCE_SCOPES['KinesisVideoConsole'] = {
    'tools/console/src/catalog.jsx',
    'tools/console/src/kinesis-video-media.jsx',
    'tools/console/src/kinesis-video-media.mjs',
    'tools/console/src/main.jsx',
}


BASE_MODELS.add('SSMInventorySnapshots')
BASE_INVARIANTS['SSMInventorySnapshots'] = {
    'CFNSealFrame',
    'CFNReadEligibility',
    'CFNAdmission',
    'CFNPrivateCheck',
    'CFNRefusalFrame',
    'CFNCommittedFrame',
    'AbortFrame',
    'CommitSnapshot',
    'Delivery',
    'DurableSchema',
    'Lifetime',
    'NoLeak',
    'OwnedNode',
    'PostWriteFence',
    'PrivateStage',
    'ReadFrame',
    'ReadProjection',
    'SchemaGate',
    'ScopedRead',
    'StageOutcome',
    'StagedExact',
    'TypeOK',
}
REQUIRED_MUTANTS['SSMInventorySnapshots'] = {
    'PublishPruneDuringCFNFinalReadback',
    'PublishCFNJournalDriftBeforeCommit',
    'CleanInventoryAtPhysicalSeal',
    'DropLeaseAtPhysicalSeal',
    'ServeHeldButSealedCFNNode',
    'UseReplacementStackForStaleDelete',
    'AcceptForeignLeaseDeployment',
    'AcceptOneStaleInventoryFence',
    'StageOnlyOneInventoryType',
    'AcceptReturnedInventoryBeforeDeleteCommit',
    'IgnoreChangedJournalBeforeDeleteCommit',
    'CommitVetoLeavesPrunedInventory',
    'CommitVetoWritesDeletionHistory',
    'CommitVetoRestartsSealedRuntime',
    'AcknowledgeStackWithOldInventory',
    'CFNDeleteRemovesSiblingInventory',
    'CFNDeleteRemovesOtherTeamInventory',
    'CFNDeleteRemovesOtherRegionInventory',
    'CFNCommitDropsHeldJournal',
    'OmitCFNOwnershipRemoval',
    'PublishCFNDeleteWithoutHistory',
    'PublishCFNDeleteWithLiveStack',
    'AcceptChangedSpelling',
    'AcceptCurrentDifferentLeaseAfterPutPreflight',
    'AcceptCursorFromRetiredIncarnation',
    'AcceptTwoItemBatch',
    'AcknowledgeLostDelivery',
    'AcknowledgePartialRetirementFault',
    'AdmitThirdLiveType',
    'AllowBeyondEndCursor',
    'AllowInstanceArnForWrite',
    'AllowPutGrantForList',
    'AllowStaleRevision',
    'ClearPeerDuringRead',
    'CompleteReadAfterPolicyLoss',
    'CopyChangedContentIntoSibling',
    'DestroySiblingOnRetirement',
    'DropRepeatedValueOnLastPage',
    'FabricateCaptureForMissingType',
    'ForgetOtherNodeSchema',
    'IgnoreCapturedTimeWhenReading',
    'IgnoreOwnershipLostAfterStaging',
    'IgnorePostPreflightRevocation',
    'IgnoreRuntimeWithdrawnAfterStaging',
    'IgnoreTokenActor',
    'IgnoreTokenPageSize',
    'KeepEmptySnapshotAfterClear',
    'KeepEpochWhenOnlyCaptureChanges',
    'KeepProvisionalSnapshotAfterLateUndo',
    'LoseInventoryOnStorageReopen',
    'OmitFollowingPage',
    'PermitUnsignedIdentity',
    'PersistTransactionLocalOwnershipLoss',
    'PersistTransactionLocalRuntimeDrop',
    'PublishDuringPreparation',
    'PublishStagedCancel',
    'PublishStagedDeadline',
    'PublishStagedFault',
    'ReplaceEpochForIdenticalContent',
    'RetainNewSchemaOnlyAfterAbort',
    'ReturnCachedDataAfterReadFault',
    'ReturnCursorAtEnd',
    'RevealMissingNodeBeforeDenial',
    'SkipFirstEntryOnResume',
    'StageDifferentCaptureTime',
    'TreatOtherRegionSchemaAsLocal',
    'TreatOtherTeamSchemaAsRegional',
    'TreatUnheldNodeAsEligible',
    'UndoCommittedWriteOnLostDelivery',
    'UseIssuedCursorAcrossNode',
    'UseIssuedCursorAcrossRegion',
    'UseIssuedCursorAcrossTeam',
    'UseIssuedCursorAcrossType',
    'UseReplacementLeaseForPendingRead',
    'WriteDifferentTargetOnCommit',
}
REQUIRED_SOURCE_SCOPES['SSMInventorySnapshots'] = {
    'internal/aws/cloudformation.go',
    'internal/aws/ssm_inventory_cloudformation.go',
    'internal/aws/ssm.go',
    'internal/aws/ssm_commands_native_state.go',
    'internal/aws/ssm_inventory.go',
    'internal/aws/ssm_inventory_binding.go',
    'internal/aws/ssm_inventory_store.go',
}


BASE_MODELS.add('CFNCallbackLifecycle')
BASE_INVARIANTS['CFNCallbackLifecycle'] = {
    'TypeOK', 'SingleWinner', 'BoundInvocation', 'BeforeDeadline',
    'ReplyMatchesDisposition', 'RestartPreservesRecord', 'TerminalRetirement',
}
REQUIRED_MUTANTS['CFNCallbackLifecycle'] = {
    'AcceptTerminal', 'IgnoreTeam', 'IgnoreNonce',
    'IgnoreInvocationLifetime', 'IgnoreResponseShape', 'AcceptLate',
    'LoseFailure', 'DropRecordOnRestart', 'DiscardPending',
}
REQUIRED_SOURCE_SCOPES['CFNCallbackLifecycle'] = {
    'internal/aws/bridge/cfnresponse.py',
    'internal/aws/cfncallback/exchange.go',
    'internal/aws/guesthttp/guesthttp.go',
    'internal/aws/cfncallback/store.go',
}


BASE_MODELS.add('CloudMapHTTPRegistry')
BASE_INVARIANTS['CloudMapHTTPRegistry'] = {
    'AtomicReceipt',
    'DelayedHealth',
    'DiscoveryRevision',
    'InvisibleStage',
    'ParentDeletion',
    'PeerIdentity',
    'RegisteredState',
    'ScopedDiscovery',
    'TypeOK',
}
REQUIRED_MUTANTS['CloudMapHTTPRegistry'] = {
    'CountHealthInRevision',
    'DeleteOccupiedService',
    'DiscoverPeer',
    'DropReceipt',
    'EarlyPublication',
    'FreezeRevision',
    'HealthImmediate',
    'IgnoreCanceledWrite',
    'IgnoreServiceGrant',
    'LosePendingHealth',
    'RepeatReceiptAfterRestart',
    'SkipDiscoveryNamespace',
    'WriteOtherTeam',
}
REQUIRED_SOURCE_SCOPES['CloudMapHTTPRegistry'] = {
    'internal/aws/catalog/cloudmap.go',
    'internal/aws/catalog/cloudmap_instances.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/servicediscovery.json',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_network.go',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/cloud-map-instances.jsx',
}


BASE_MODELS.add('Cloud9Memberships')
BASE_INVARIANTS['Cloud9Memberships'] = {
    'LiveOperations',
    'TypeOK',
    'Admission',
    'RefusalFrame',
    'OwnerIdentity',
    'DurableIdentity',
    'Cleanup',
}
REQUIRED_MUTANTS['Cloud9Memberships'] = {
    'DiscardValidInvitation',
    'SkipSharedPermissionUpdate',
    'AcceptRetiredRole',
    'AdmitForeignAuthority',
    'ReplaceHistoricalMember',
    'AcceptDeniedWrite',
    'CommitCanceledWrite',
    'MutateOwnerRequest',
    'InventLegacyOwner',
    'PublishUnknownOwner',
    'AdvanceStoredGeneration',
    'ReuseExpiredSession',
    'OrphanMembership',
}
REQUIRED_SOURCE_SCOPES['Cloud9Memberships'] = {
    'internal/aws/catalog/cloud9_memberships.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/cloud9.json',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/cloud9_session.go',
    'internal/server/access.go',
    'internal/server/server.go',
}


BASE_MODELS.add('GCPInterconnectLocationDirectory')
BASE_INVARIANTS['GCPInterconnectLocationDirectory'] = {
    'TypeOK',
    'ReadAgreement',
    'PublishedOnly',
    'ScopedLinks',
    'KnownPair',
    'RestartDropsCursor',
}
REQUIRED_MUTANTS['GCPInterconnectLocationDirectory'] = {
    'IgnoreOwner',
    'IgnoreProject',
    'AcceptInvalidQuery',
    'InventOrder',
    'InventMissing',
    'AcceptForeignCursor',
    'AcceptStaleCursor',
    'LosePublicResult',
    'InventAvailability',
    'ReturnPeerScope',
    'FollowWrongFamily',
    'ShowUnrelatedPair',
    'KeepRestartCursor',
}
REQUIRED_SOURCE_SCOPES['GCPInterconnectLocationDirectory'] = {
    'internal/gcp/catalog/interconnect_locations.go',
    'internal/gcp/catalog/cloud_locations.go',
    'internal/gcp/catalog/cloud_locations_test.go',
    'internal/gcp/catalog/apis.go',
    'internal/gcp/catalog/apis_compute.go',
    'internal/gcp/catalog/engine.go',
    'internal/gcp/catalog/semantics.go',
    'internal/gcp/catalog/spec.go',
    'internal/gcp/catalog/openapi.go',
    'internal/gcp/catalog/selection.json',
    'internal/gcp/catalog/models/cloudlocationfinder.v1.json',
    'internal/gcp/catalog/models/compute.v1.json',
    'test/e2e/gcp_catalog_fixtures/cloudlocationfinder.v1.json',
    'test/e2e/gcp_catalog_console.py',
    'tools/console/src/gcp-catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-inputs.json',
    'tools/console/bundle-digests.json',
}


BASE_MODELS.add('BedrockFoundationCatalog')
BASE_INVARIANTS['BedrockFoundationCatalog'] = {
    'AuthorityFirst',
    'ActionResource',
    'LocalInventory',
    'IdentityFields',
    'ReadOutcome',
    'NoGeneration',
}
REQUIRED_MUTANTS['BedrockFoundationCatalog'] = {
    'ReadBeforeAuthorization',
    'WildcardGet',
    'ReadPeer',
    'LeakBackendIdentity',
    'FabricateMissingSuccess',
    'RunBackend',
}
REQUIRED_SOURCE_SCOPES['BedrockFoundationCatalog'] = {
    'internal/aws/catalog/bedrock_foundation_models.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/bedrock.json',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ml.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
}


BASE_MODELS.add('CURReportDelivery')
BASE_INVARIANTS['CURReportDelivery'] = {
    'TypeOK',
    'AuthorizedDelivery',
    'RefusalPreservesFrame',
    'NoForeignAdoption',
    'PublishedFilesAgree',
    'Reproducible',
    'DeleteRetainsFiles',
    'PeerAndWorkloadPreserved',
    'RestartKeepsDelivery',
    'ReadLatestDefinition',
}
REQUIRED_MUTANTS['CURReportDelivery'] = {
    'SkipCURGrant',
    'SkipSourceGrant',
    'SkipOutputGrant',
    'SkipDestination',
    'SkipRegion',
    'SkipInput',
    'SkipCancellation',
    'SkipStorageFailure',
    'PersistPartialOnFailure',
    'OverwriteForeign',
    'UseUnmeasuredBytes',
    'PublishUnmatchedManifest',
    'VersionIdenticalSnapshot',
    'RemovePublishedFiles',
    'ChangeUnrelatedTeam',
    'ForgetOutputOnRestart',
    'DisplayStaleSelection',
}
REQUIRED_SOURCE_SCOPES['CURReportDelivery'] = {
    'internal/aws/catalog/cur_delivery.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/cost_usage_reports.go',
    'internal/server/server.go',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
}


BASE_MODELS.add('CostExplorerMeasuredQueries')
BASE_INVARIANTS['CostExplorerMeasuredQueries'] = {
    'TypeOK', 'CaptureAtomic', 'PeerIsolation',
    'ReadFrame', 'Admission', 'MissingDay',
    'DailyValue', 'TagValue', 'ForecastValue',
}
REQUIRED_MUTANTS['CostExplorerMeasuredQueries'] = {
    'PublishDenied', 'PublishRollback', 'PublishCancel', 'PublishInvalidStoredTags',
    'LoseCaptureOnRestart', 'PublishToPeer', 'ChangeLedgerOnRead',
    'IgnoreCEPermission', 'IgnoreSourceList', 'IgnoreForeignView',
    'IgnoreTagsPermission', 'IgnoreCursorPrincipal', 'IgnoreCursorQuery',
    'IgnoreCursorSamples', 'FabricatePastDay', 'SumDailySamples',
    'ReadPeerDaily', 'InventTag', 'ForecastWithoutHistory',
    'ForecastLatestOnly', 'RepricePriorSample', 'UseUnmatchedTags',
}
REQUIRED_SOURCE_SCOPES['CostExplorerMeasuredQueries'] = {
    'internal/aws/s3tags/tags.go', 'internal/aws/s3_tags.go',
    'cmd/simulator/main.go', 'internal/aws/billingusage/s3.go', 'internal/aws/catalog/ce_observations.go',
    'internal/aws/catalog/ce_query.go', 'internal/aws/catalog/ce_reports.go', 'internal/aws/catalog/cur_delivery.go',
    'internal/aws/catalog/describe.go', 'internal/aws/catalog/engine.go', 'internal/aws/catalog/services_ops2.go',
    'internal/aws/catalog/spec.go', 'internal/server/sakura_provider.go', 'internal/server/server.go',
    'tools/console/src/cost-explorer.jsx',
}


BASE_MODELS.add('BudgetUsageThreshold')
BASE_INVARIANTS['BudgetUsageThreshold'] = {
    'Admitted',
    'ActualSpend',
    'StrictBoundary',
    'DeliveryOnce',
    'SentUntilRollover',
    'PendingOnly',
    'NoIAMChange',
    'MonthReset',
    'OnlyObservedRead',
    'AtomicRefusal',
    'DeleteCleanup',
    'NewGeneration',
    'PeerIsolated',
    'RestartPreserves',
    'TypeOK',
}
REQUIRED_MUTANTS['BudgetUsageThreshold'] = {
    'SkipBudgetGrant',
    'SkipSourceGrant',
    'WrongTeam',
    'WrongUsageFilter',
    'ReuseBudget',
    'ReusePolicy',
    'IgnoreSQLFailure',
    'CancelledWriter',
    'IgnorePassRole',
    'InventBytes',
    'TriggerAtEquality',
    'DuplicateNotice',
    'ForgetReceipt',
    'NoPendingAction',
    'ApplyPermission',
    'RetainLastPeriod',
    'ReadResamples',
    'LeavePartialWrite',
    'RetainDeletedNotices',
    'RecreateSameBudget',
    'ChangePeer',
    'ForgetOnRestart',
}
REQUIRED_SOURCE_SCOPES['BudgetUsageThreshold'] = {
    'internal/aws/billingusage/s3.go',
    'internal/aws/budget_targets.go',
    'internal/aws/catalog/budget_actions.go',
    'internal/aws/catalog/budget_evaluation.go',
    'internal/aws/catalog/budget_notifications.go',
    'internal/aws/catalog/describe.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/budgets.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ops.go',
    'internal/server/budget_notices.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/src/budget-usage.jsx',
    'tools/console/src/catalog.jsx',
}


BASE_MODELS.add('MigrationHubTracking')
BASE_INVARIANTS['MigrationHubTracking'] = {
    'TypeOK',
    'RefusalFrame',
    'PeerFrame',
    'NoForeignRead',
    'ActualInventory',
    'LinksRequireInventory',
    'History',
    'ReportedApplication',
    'ImportCleanup',
    'PositiveOperations',
    'Cleanup',
}
REQUIRED_MUTANTS['MigrationHubTracking'] = {
    'AcceptDenied',
    'SkipSourceRead',
    'AcceptMalformed',
    'CommitOnFault',
    'SaveDryRun',
    'MutatePeer',
    'LeakLookup',
    'DropServerMembership',
    'LinkPhantom',
    'OverwriteHistory',
    'DuplicateOrStaleReport',
    'InventApplicationReport',
    'LoseSecondAppReport',
    'DeleteSourceWithImport',
    'KeepLinkOnUnlink',
    'SkipFinalCleanup',
}
REQUIRED_SOURCE_SCOPES['MigrationHubTracking'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/services_migration.go',
    'internal/aws/catalog/services_migration_test.go',
    'internal/aws/catalog/migration_inventory.go',
    'internal/aws/catalog/migration_workflow.go',
    'internal/aws/catalog/discovery_import.go',
    'internal/aws/catalog/discovery_configurations.go',
    'internal/aws/catalog/migration_inventory_test.go',
    'internal/aws/catalog/migration_boundaries_test.go',
    'internal/aws/catalog/models/mgh.json',
    'internal/aws/catalog/models/discovery.json',
    'internal/aws/catalog/selection.json',
    'internal/core/object_snapshot.go',
    'internal/server/server.go',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/mgh.json',
    'test/e2e/catalog_fixtures/discovery.json',
    'test/e2e/migration_hub.py',
}


BASE_MODELS.add('MigrationHubInventoryView')
BASE_INVARIANTS['MigrationHubInventoryView'] = {
    'TypeOK',
    'CurrentScope',
    'MatchingResponse',
    'SuccessfulRead',
    'ActiveOwner',
    'Readback',
    'BoundWrite',
}
REQUIRED_MUTANTS['MigrationHubInventoryView'] = {
    'ShowOldScope',
    'AcceptForeignReply',
    'ShowErrorAsSuccess',
    'AcceptObsoleteOwner',
    'HideAuthoritativeRead',
    'WriteBeforeRead',
    'DropValidWrite',
}
REQUIRED_SOURCE_SCOPES['MigrationHubInventoryView'] = {
    'tools/console/src/catalog.jsx',
    'tools/console/src/migration-hub.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-inputs.json',
    'tools/console/bundle-digests.json',
    'test/e2e/migration_hub.py',
}


BASE_MODELS.add('TimestreamRecordLifecycle')
BASE_INVARIANTS['TimestreamRecordLifecycle'] = {
    'TypeOK',
    'VersionAgreement',
    'CommittedCount',
    'PeerFrame',
    'ScopedSnapshot',
    'RetiredSnapshot',
}
REQUIRED_MUTANTS['TimestreamRecordLifecycle'] = {
    'WriteDenied',
    'PublishRollback',
    'RegressVersion',
    'AcknowledgeDenied',
    'CancelValidSibling',
    'CountRejectedSibling',
    'ChangePeer',
    'ReadDenied',
    'ShareCursor',
    'RecomputePage',
    'KeepRetiredSnapshot',
    'KeepExpiredRecord',
}
REQUIRED_SOURCE_SCOPES['TimestreamRecordLifecycle'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/spec.go',
    'internal/aws/catalog/timestream_records.go',
    'internal/aws/catalog/timestream_query.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/timestream-write.json',
    'internal/aws/catalog/models/timestream-query.json',
}


BASE_MODELS.add('PCSQueueAssociations')
BASE_INVARIANTS['PCSQueueAssociations'] = {
    'TypeOK', 'DeletionGuard', 'NoDanglingReferences', 'SameScope',
    'DeniedUnchanged', 'CanceledUnchanged', 'RejectedUnchanged',
}
REQUIRED_MUTANTS['PCSQueueAssociations'] = {
    'MissingLiveReference', 'CrossClusterReference', 'DeleteReferencedGroup',
    'DeniedMutation', 'CanceledMutation',
}
REQUIRED_SOURCE_SCOPES['PCSQueueAssociations'] = {
    'internal/aws/catalog/engine.go', 'internal/aws/catalog/pcs_availability.go',
    'internal/aws/catalog/pcs_authorization.go',
    'internal/aws/catalog/pcs_queue_references.go',
    'internal/aws/catalog/semantics.go', 'internal/aws/catalog/services_compute3.go',
}


BASE_MODELS.add('OrganizationsMembership')
BASE_INVARIANTS['OrganizationsMembership'] = {
    'NoOrphanAttachments',
    'TypeOK',
    'RefusalAtomic',
    'OtherTeamPreserved',
    'ActualDirectory',
    'CreationReceipt',
    'NativeGeneration',
    'OneCorrectParent',
    'MembershipHistory',
}
REQUIRED_MUTANTS['OrganizationsMembership'] = {
    'LeaveOneTargetLink',
    'SkipIAM',
    'SkipSource',
    'SkipCommit',
    'ChangePeer',
    'SkipRoot',
    'DropOU',
    'CompleteAtSubmission',
    'KeepPending',
    'WrongGeneration',
    'JoinWrongParent',
    'LoseMovedParent',
    'DropMoveEvent',
    'KeepLeftMember',
    'EraseHistoryAtLeave',
    'KeepDeletedOrg',
}
REQUIRED_SOURCE_SCOPES['OrganizationsMembership'] = {
    'internal/aws/organizations/recovery_test.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/organizations/transaction_test.go',
    'internal/aws/organizations/scp.go',
    'internal/server/organizations_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/organizations.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/organizations.json',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'internal/aws/organizations/organizations_test.go',
    'test/e2e/catalog_fixtures/organizations.json',
    'test/e2e/organizations_console.py',
    'internal/aws/organizations/store.go',
    'internal/aws/organizations/accounts.go',
    'internal/aws/organizations/lists.go',
    'internal/aws/organizations/tree.go',
    'test/e2e/aws_catalog_fixtures.py',
}


BASE_MODELS.add('OrganizationsSCP')
BASE_INVARIANTS['OrganizationsSCP'] = {
    'TypeOK',
    'MemberDecision',
    'ManagementDecision',
    'UnknownPrincipalDenied',
}
REQUIRED_MUTANTS['OrganizationsSCP'] = {
    'IgnoreMemberIAM',
    'IgnoreManagementIAM',
    'IgnoreMemberOwnership',
    'IgnoreAllSCP',
    'DropRoot',
    'DropAccount',
    'IgnoreOU',
    'ApplyOldOU',
    'IgnoreNarrowAction',
    'DenyAsAllow',
    'ConstrainManagement',
    'AllowUnknown',
}
REQUIRED_SOURCE_SCOPES['OrganizationsSCP'] = {
    'internal/aws/organizations/recovery_test.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/organizations/transaction_test.go',
    'internal/server/organizations_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/organizations.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/organizations.json',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'internal/aws/organizations/organizations_test.go',
    'test/e2e/catalog_fixtures/organizations.json',
    'test/e2e/organizations_console.py',
    'cmd/simulator/main.go',
    'internal/aws/organizations/store.go',
    'internal/aws/organizations/tree.go',
    'internal/aws/organizations/scp.go',
    'internal/aws/organizations/lists.go',
}


REQUIRED_SOURCE_SCOPES['CatalogConsoleEpoch'] = {
    'internal/server/web/app.js',
    'test/e2e/organizations_console.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/cloudwatch-metrics.jsx',
    'tools/console/src/cloudwatch-metrics.mjs',
    'tools/console/src/conductor-group-report.jsx',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/emulator-resources.jsx',
    'tools/console/src/emulator-resources.mjs',
    'tools/console/src/gcp-catalog.jsx',
    'tools/console/src/global-navigation.jsx',
    'tools/console/src/main.jsx',
    'tools/console/src/organizations.jsx',
    'tools/console/src/organizations.mjs',
    'tools/console/src/request-failure.mjs',
    'tools/console/src/resource-group-members.jsx',
    'tools/console/test/emulator-resources.test.mjs',
    'tools/console/test/mounted-console.mjs',
}

BASE_MODELS.add('KinesisStreamRecords')
BASE_INVARIANTS['KinesisStreamRecords'] = {
    'TypeOK',
    'BatchAgreement',
    'IteratorAgreement',
    'RestartKeepsPosition',
    'RetentionAgreement',
    'ScopedRecordView',
}
REQUIRED_MUTANTS['KinesisStreamRecords'] = {
    'IgnoreWriteIAM',
    'AcknowledgeRolledBack',
    'RejectPartialBatch',
    'ReportWholeBatch',
    'CorruptRecordBytes',
    'PublishWrongShard',
    'ReuseSequence',
    'ReadAsDenied',
    'ReadOtherTeam',
    'ReadOtherRegion',
    'ReuseDeletedStream',
    'ReadExpiredIterator',
    'MixShards',
    'SkipFirstRecord',
    'RepeatCursor',
    'LoseIteratorOnRestart',
    'RestoreExpiredAfterExtension',
    'RetainExpiredAfterShrink',
    'ChangeRetentionOnFailure',
    'PublishLateShardRead',
}
REQUIRED_SOURCE_SCOPES['KinesisStreamRecords'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/spec.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_analytics.go',
    'internal/aws/catalog/kinesis_io.go',
    'internal/aws/catalog/kinesis_records.go',
    'internal/aws/catalog/kinesis_shards.go',
    'internal/aws/catalog/kinesis_reference.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/kinesis.json',
    'internal/aws/catalog/openapi.go',
    'tools/console/src/catalog.jsx',
    'tools/console/src/kinesis-data-streams.jsx',
    'tools/console/src/kinesis-data-streams.mjs',
    'tools/console/src/main.jsx',
    'tools/console/src/kinesis-stream-records.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-inputs.json',
    'tools/console/bundle-digests.json',
}


BASE_MODELS.add('RegionalLicenseManager')
BASE_INVARIANTS['RegionalLicenseManager'] = {
    'TypeOK',
    'RejectedAtomic',
    'AcceptedResource',
    'AcceptedOperation',
    'DoneSnapshot',
    'ForgottenHandle',
    'PrivateRead',
    'LocalRead',
    'CalendarCount',
    'PeerFrame',
}
REQUIRED_MUTANTS['RegionalLicenseManager'] = {
    'AuthorizeForeignScope',
    'AdmitDisabledProject',
    'AcceptUnknownProduct',
    'AdmitOutOfRangeCount',
    'IgnoreCommitFailure',
    'PermitSecondRegionalProduct',
    'ModifyWrongConfiguration',
    'DropSuccessfulResource',
    'LoseOperationReceipt',
    'PublishEmptySnapshot',
    'DeleteResourceWhenForgetting',
    'ExposeForeignRead',
    'DropOwnerRead',
    'IgnoreScheduledReduction',
    'ChangeOtherProject',
}
REQUIRED_SOURCE_SCOPES['RegionalLicenseManager'] = {
    'internal/gcp/licensemanager/model.go',
    'internal/gcp/licensemanager/store.go',
    'internal/gcp/licensemanager/http.go',
    'internal/gcp/licensemanager/engine_test.go',
    'internal/server/cloud_storage.go',
    'internal/server/gcp_licensemanager.go',
    'internal/server/server.go',
    'cmd/simulator/main.go',
    'tools/console/src/gcp-license-manager.jsx',
    'tools/console/src/gcp-license-manager.mjs',
    'tools/console/src/main.jsx',
    'tools/console/src/console-navigation.mjs',
    'internal/server/apidocs/gcp-license-manager-init.js',
    'internal/server/apidocs/gcp-license-manager/licensemanager.v1.json',
    'test/e2e/gcp_license_manager.py',
}


BASE_MODELS.add('RegionalLicenseView')
BASE_INVARIANTS['RegionalLicenseView'] = {
    'TypeOK',
    'SwitchClears',
    'RejectedFrame',
    'ConfirmedRead',
    'OwnScopeOnly',
}
REQUIRED_MUTANTS['RegionalLicenseView'] = {
    'PreserveOldVisibleScope',
    'AcceptChangedScope',
    'AcceptPending',
    'AcceptUntyped',
    'AcceptOtherTarget',
    'SkipNativeRead',
    'HideConfirmedRead',
}
REQUIRED_SOURCE_SCOPES['RegionalLicenseView'] = {
    'internal/server/gcp_licensemanager.go',
    'internal/server/server.go',
    'tools/console/src/gcp-license-manager.jsx',
    'tools/console/src/gcp-license-manager.mjs',
    'tools/console/src/main.jsx',
    'tools/console/src/console-navigation.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-inputs.json',
    'tools/console/bundle-digests.json',
    'internal/server/apidocs/gcp-license-manager-init.js',
    'test/e2e/gcp_license_manager.py',
}


BASE_MODELS.add('GCPErrorReporting')
BASE_INVARIANTS['GCPErrorReporting'] = {
    'TypeOK',
    'ProjectAuthority',
    'SourceReceipt',
    'OccurrenceReceipt',
    'RecurrenceState',
    'CleanupPreservesOriginal',
    'RefusalFrame',
    'RestartFrame',
    'BoundedStorage',
}
REQUIRED_MUTANTS['GCPErrorReporting'] = {
    'SkipOwner',
    'SkipProject',
    'LoseSource',
    'CountMuted',
    'LoseDerived',
    'IgnoreResolved',
    'DeleteOriginal',
    'EraseGroup',
    'MutateOnRefusal',
    'LoseStateOnRestart',
    'IgnoreBudget',
}
REQUIRED_SOURCE_SCOPES['GCPErrorReporting'] = {
    'internal/gcp/errorreporting/model.go',
    'internal/gcp/errorreporting/store.go',
    'internal/gcp/errorreporting/http.go',
    'internal/gcp/errorreporting/list.go',
    'internal/server/cloud_storage.go',
    'internal/server/gcp_error_reporting.go',
    'internal/server/server.go',
}


BASE_MODELS.add('GCPErrorReportingView')
BASE_INVARIANTS['GCPErrorReportingView'] = {
    'TypeOK',
    'OwnerView',
    'NoForeignEdit',
    'AcknowledgedOnly',
}
REQUIRED_MUTANTS['GCPErrorReportingView'] = {
    'KeepOldView',
    'AcceptStaleRead',
    'EditPeer',
    'AcceptStaleWrite',
    'PublishFailedWrite',
}
REQUIRED_SOURCE_SCOPES['GCPErrorReportingView'] = {
    'internal/server/gcp_error_reporting.go',
    'internal/server/web/app.js',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/main.jsx',
    'tools/console/src/gcp-error-reporting.jsx',
    'tools/console/src/gcp-error-reporting.mjs',
    'internal/server/apidocs/gcp-error-reporting-init.js',
    'tools/console/bundle-inputs.json',
    'tools/console/bundle-digests.json',
}


BASE_MODELS.add('ConductorGroupBilling')

BASE_INVARIANTS['ConductorGroupBilling'] = {
    'TypeOK',
    'StagedInvisible',
    'PeerOwned',
    'GroupAdmission',
    'MembershipCoherent',
    'ChargeAdmission',
    'ReplayOutcome',
    'DailyObservations',
    'ReadOnly',
    'ResultVisible',
    'ExactBase',
    'ExactPrice',
    'ExactMargin',
}

REQUIRED_MUTANTS['ConductorGroupBilling'] = {
    'AllowDenyGroup',
    'AllowForeignGroup',
    'AllowDuplicate',
    'AllowNoPlan',
    'AllowAbortGroup',
    'AllowDenyFee',
    'AllowForeignFee',
    'AllowAbortFee',
    'DropReverseOwnership',
    'AdoptPayerWithoutEnrollment',
    'EarlyVisibleGroup',
    'PublishPendingFee',
    'ChargeOtherStore',
    'LoseChargeOnRestart',
    'AcknowledgeConflict',
    'IncludePriorPeriod',
    'IncludeBeforePrimaryJoin',
    'IncludeAmbiguousPrimaryJoin',
    'IncludeForeignCapture',
    'IncludeAmbiguousPrimaryLeave',
    'IncludeWrongGeneration',
    'IncludeFutureCapture',
    'ApplyCostAfterDeparture',
    'AdoptRecreatedMember',
    'IgnoreObservedRate',
    'AccumulateDuplicateDay',
    'UseAbsentGroupOwner',
    'DiscardMeasuredZero',
    'AcceptUnsupportedRule',
    'AcceptPastReport',
    'UseAdjustedBase',
    'DiscardDiscount',
    'ChargeTwice',
    'CreditsIncreaseCost',
    'UseChargedAmountAsMargin',
    'ReturnDeletedFee',
    'ReportDeletesObservedRow',
}

REQUIRED_SOURCE_SCOPES['ConductorGroupBilling'] = {
    'internal/aws/catalog/conductor_charges.go',
    'internal/aws/catalog/conductor_groups.go',
    'internal/aws/catalog/conductor_reports.go',
    'internal/aws/catalog/conductor_pricing.go',
    'internal/aws/catalog/ce_observations.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/organizations/store.go',
}

BASE_MODELS.add('ConductorPricingMembership')

BASE_INVARIANTS['ConductorPricingMembership'] = {
    'TypeOK',
    'StagedInvisible',
    'PeerOwned',
    'Admission',
    'ReverseCoherent',
    'CountsCoherent',
    'CreateReceipt',
    'ReplayReply',
}

REQUIRED_MUTANTS['ConductorPricingMembership'] = {
    'AdmitNoPlan',
    'AdmitNoRule',
    'AdmitForeign',
    'AdmitMissingRule',
    'AdmitDuplicate',
    'AdmitAbort',
    'ExposeStagedLink',
    'TouchOtherTeam',
    'OneWayAssociation',
    'ForgetOtherPlans',
    'StalePlanSize',
    'StaleRuleCounter',
    'KeepDeletedPlan',
    'SkipDuplicateOrMissingEdges',
    'LoseCreateToken',
    'ClearMembershipOnRestart',
    'DoubleCountOnReplay',
    'AcknowledgeConflictingCreate',
}

REQUIRED_SOURCE_SCOPES['ConductorPricingMembership'] = {
    'internal/aws/catalog/conductor_pricing.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/billingconductor.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ops.go',
}


BASE_MODELS.add('WellArchitectedMilestones')
BASE_INVARIANTS['WellArchitectedMilestones'] = {
    'TypeOK',
    'DeniedAtomic',
    'PeerFrame',
    'NoForeignRead',
    'PublishedBeforeAttach',
    'LiveSelection',
    'FirstSnapshot',
    'DistinctMilestones',
    'CleanReassociation',
    'RestoreReassociation',
    'Cleanup',
    'PositiveOperations',
}
REQUIRED_MUTANTS['WellArchitectedMilestones'] = {
    'AllowForeignWrite',
    'IgnoreCommitFailure',
    'TouchPeerOnSave',
    'RevealForeignSnapshot',
    'AttachUnpublished',
    'LosePositiveImport',
    'LosePositivePublish',
    'MiscalculateMedium',
    'ForgetFirstReceipt',
    'RewriteHistoryWithLiveAnswer',
    'CopyFirstIntoSecond',
    'PreserveDetachedAnswers',
    'DropDetachedAnswers',
    'RestoreEmptyAnswers',
    'EraseHistoryOnLensRemoval',
    'OrphanSnapshotsOnDelete',
}
REQUIRED_SOURCE_SCOPES['WellArchitectedMilestones'] = {
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/wellarchitected_boundaries_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/wellarchitected.go',
    'internal/aws/catalog/wellarchitected_lens.go',
    'internal/aws/catalog/wellarchitected_review.go',
    'internal/aws/catalog/wellarchitected_milestone.go',
    'internal/aws/catalog/wellarchitected_test.go',
    'internal/aws/catalog/services_ops_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/wellarchitected.json',
    'test/e2e/catalog_fixtures/wellarchitected.json',
    'test/e2e/wellarchitected_review.py',
}


BASE_MODELS.add('WellArchitectedReviewView')
BASE_INVARIANTS['WellArchitectedReviewView'] = {
    'TypeOK',
    'MatchingView',
    'ImmutableSelection',
    'CurrentReply',
    'SuccessfulRead',
    'ActiveRequest',
    'Readback',
    'NativeWrite',
}
REQUIRED_MUTANTS['WellArchitectedReviewView'] = {
    'KeepPriorView',
    'EditHistoricalAnswer',
    'AcceptOtherScope',
    'ShowFailedRead',
    'AcceptCanceledRead',
    'DiscardCurrentResult',
    'DropConfirmedWrite',
}
REQUIRED_SOURCE_SCOPES['WellArchitectedReviewView'] = {
    'tools/console/src/catalog.jsx',
    'tools/console/src/wellarchitected-review.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-inputs.json',
    'tools/console/bundle-digests.json',
    'test/e2e/wellarchitected_review.py',
}


# Console VPC deletion review, confirmation re-read and non-cascading DeleteVpc.
BASE_MODELS.add('EC2NativeVPCDeleteReview')
BASE_INVARIANTS['EC2NativeVPCDeleteReview'] = {
    'TypeOK',
    'OtherFrame',
    'ReviewedOnly',
    'CleanStart',
    'DoneMeansGone',
    'StopReport',
    'NonCascadingAPI',
    'VpcDependency',
}
REQUIRED_MUTANTS['EC2NativeVPCDeleteReview'] = {
    'SkipReadyCheck',
    'SkipStartRecheck',
    'DeleteFromFreshRead',
    'ReviewOtherVpc',
    'DoneWithoutServerCheck',
    'CascadingDeleteVpc',
    'ReportRefusedAsDeleted',
}
REQUIRED_SOURCE_SCOPES['EC2NativeVPCDeleteReview'] = {
    'tools/console/src/ec2-vpc-delete.mjs',
    'tools/console/src/ec2-vpc-delete-review.jsx',
    'tools/console/src/ec2-readonly.jsx',
    'internal/aws/ec2_vpc.go',
    'internal/server/web/app.js',
    'tools/console/bundle-inputs.json',
    'tools/console/bundle-digests.json',
    'test/console/ec2_vpc_delete_browser.cjs',
}

BASE_MODELS.add('TelcoBlueprints')
BASE_INVARIANTS['TelcoBlueprints'] = {
    'TypeOK',
    'Admission',
    'Refusal',
    'PeerFrame',
    'Reopened',
    'Deleted',
    'Transition',
    'History',
    'Readback',
}
REQUIRED_MUTANTS['TelcoBlueprints'] = {
    'IgnoreEnablement',
    'DifferentActor',
    'DifferentTeam',
    'DifferentProject',
    'DifferentCluster',
    'ImportUnknownSource',
    'AdmitMalformedFile',
    'ExceedRegionalQuota',
    'EditDuringReview',
    'ApproveWithoutProposal',
    'ExceedRevisionLimit',
    'IgnoreFailedCommit',
    'LeakRejectedRead',
    'DeleteInPeerRegion',
    'ForgetOnRestart',
    'KeepHistoryOnDelete',
    'RejectKeepsProposal',
    'OverwriteOlderRevisions',
    'CurrentFileForRevision',
    'ReadPeerRegion',
}
REQUIRED_SOURCE_SCOPES['TelcoBlueprints'] = {
    'internal/gcp/telcoautomation/model.go',
    'internal/gcp/telcoautomation/store.go',
    'internal/gcp/telcoautomation/http.go',
    'internal/gcp/telcoautomation/engine_test.go',
    'internal/server/cloud_storage.go',
    'internal/server/gcp_telcoautomation.go',
    'internal/server/server.go',
    'cmd/simulator/main.go',
    'tools/console/src/gcp-telco-automation.jsx',
    'tools/console/src/gcp-telco-automation.mjs',
    'tools/console/src/main.jsx',
    'tools/console/src/console-navigation.mjs',
    'internal/server/apidocs/gcp-telco-automation-init.js',
    'internal/server/apidocs/gcp-telco-automation/telcoautomation.v1.json',
    'test/e2e/gcp_telco_automation.py',
}


def validate_registry_inventory(models):
    """Reject missing controls before opening any individual model files."""
    ids = set()
    for model in models:
        require(isinstance(model, dict) and set(model) == {'id', 'model', 'config', 'bounds', 'properties', 'limits', 'source_scope', 'mutants'}, 'invalid model fields')
        name = model['id']
        require(isinstance(name, str) and IDENTIFIER.fullmatch(name) and name not in ids, 'invalid or duplicate model id')
        ids.add(name)
        require(isinstance(model['properties'], list) and all(isinstance(prop, str) for prop in model['properties']), 'invalid model properties')
        require(BASE_INVARIANTS.get(name, set()) <= set(model['properties']), 'an existing required invariant was removed')
        require(isinstance(model['mutants'], list) and model['mutants'], 'model needs a sensitivity control')
        mutant_ids = set()
        for mutant in model['mutants']:
            require(isinstance(mutant, dict) and set(mutant) == {'id', 'edits', 'expect_invariant'}, 'invalid mutant fields')
            require(isinstance(mutant['id'], str) and IDENTIFIER.fullmatch(mutant['id']) and mutant['id'] not in mutant_ids, 'invalid mutant id')
            mutant_ids.add(mutant['id'])
        require(REQUIRED_MUTANTS.get(name, set()) <= mutant_ids, 'a required mutation control was removed')
    return ids


def load_registry(root, relative='formal/models.json'):
    root = Path(root)
    registry_path = asset(root, relative)
    try:
        registry = load_json(registry_path.read_text())
    except (ValueError, UnicodeError) as error:
        raise GateError('invalid model registry') from error
    require(set(registry) == {'version', 'tool', 'models'} and type(registry['version']) is int and registry['version'] == 1, 'unsupported model registry schema')
    tool = registry['tool']
    require(set(tool) == {'version', 'checksum_file', 'release_url'} and tool['version'] == '1.7.4', 'unsupported TLC tool declaration')
    checksum = asset(root, tool['checksum_file']).read_text().strip().split()
    require(len(checksum) == 2 and re.fullmatch(r'[a-f0-9]{64}', checksum[0]) and checksum[1] == 'tla2tools.jar', 'invalid TLC checksum declaration')
    require(tool['release_url'] == 'https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar', 'unexpected TLC download origin')
    models = registry['models']
    require(isinstance(models, list) and models, 'empty model registry')
    ids = validate_registry_inventory(models)
    files = set()
    for model in models:
        name = model['id']
        require(model['model'] == f'formal/{name}.tla' and model['config'] == f'formal/{name}.cfg', 'model/config path mismatch')
        source, config = asset(root, model['model']).read_text(), asset(root, model['config']).read_text()
        files.update((model['model'], model['config']))
        require(len(re.findall(r'\bMODULE\s+' + re.escape(name) + r'\b', source)) == 1, 'model module declaration mismatch')
        if name == 'CognitoUserPoolMetadata':
            require(model['bounds'] == COGNITO_METADATA_BOUNDS, 'Cognito metadata model bounds changed')
            require(config == COGNITO_METADATA_CONFIG, 'Cognito metadata model configuration changed')
        if name in BATTLE_INTEGRATION_EXPECTED:
            require(model['bounds'] == BATTLE_INTEGRATION_EXPECTED[name]['bounds'], 'Battle integration bounds changed')
            require(config == BATTLE_INTEGRATION_CONFIGS[name], 'Battle integration configuration changed')
        if name == 'EC2GuestAttachmentLifecycle':
            require(model['bounds'] == EC2_ATTACHMENT_BOUNDS, 'EC2 attachment bounds changed')
            require(config == EC2_ATTACHMENT_CONFIG, 'EC2 attachment configuration changed')
        if name in OWNED_COMPOSITION_BOUNDS:
            require(model['bounds'] == OWNED_COMPOSITION_BOUNDS[name], 'owned composition bounds changed')
            require(config == OWNED_COMPOSITION_CONFIG[name], 'owned composition configuration changed')
        if name == 'CommandDispatchLifecycle':
            require(model['bounds'] == COMMAND_DISPATCH_BOUNDS, 'command dispatch bounds changed')
            require(config == COMMAND_DISPATCH_CONFIG, 'command dispatch configuration changed')
        require(isinstance(model['bounds'], str) and model['bounds'].strip() and isinstance(model['limits'], str) and model['limits'].strip(), 'model bounds/limits must be explicit')
        require(isinstance(model['properties'], list) and len(model['properties']) == len(set(model['properties'])) and set(model['properties']) == set(invariants(config, name)), 'registry/config invariants mismatch')
        require(isinstance(model['source_scope'], list) and all(isinstance(p, str) and p and not Path(p).is_absolute() and '..' not in Path(p).parts and not any(c in p for c in '*?[') for p in model['source_scope']), 'source scope must name exact reviewed paths')
        require(len(set(model['source_scope'])) == len(model['source_scope']), 'duplicate model source scope')
        if name in REQUIRED_SOURCE_SCOPES:
            require(set(model['source_scope']) == REQUIRED_SOURCE_SCOPES[name], 'required exact source scope changed')
        for path in model['source_scope']:
            asset(root, path)
        for mutant in model['mutants']:
            require(mutant['expect_invariant'] in model['properties'], 'mutant expects unchecked invariant')
            apply_mutant(source, name, mutant)
        if name == 'SupportCaseLifecycle':
            expected = [{'id': mid, 'edits': [{'old': old, 'new': new, 'count': 1}], 'expect_invariant': inv}
                        for mid, old, new, inv in SUPPORT_CASE_CONTROLS]
            require(model['mutants'] == expected, 'Support case controls changed')
        if name == 'KMSScheduledDeletion':
            expected = [{'id': mid, 'edits': [{'old': old, 'new': new, 'count': 1}], 'expect_invariant': inv}
                        for mid, old, new, inv in KMS_DELETION_CONTROLS]
            require(model['mutants'] == expected, 'KMS deletion controls changed')
        if name == 'KMSRoleGrantLifecycle':
            expected = [{'id': mid, 'edits': [{'old': old, 'new': new, 'count': 1}], 'expect_invariant': inv}
                        for mid, old, new, inv in KMS_ROLE_GRANT_CONTROLS]
            require(model['mutants'] == expected, 'KMS role grant controls changed')
        if name == 'SARPolicyAuthorizationTarget':
            require(model['mutants'] == SAR_POLICY_TARGET_MUTATIONS, 'SAR policy target controls changed')
        if name == 'SakuraServerReadEpoch':
            require(model['mutants'] == SAKURA_SERVER_READ_EPOCH_MUTATIONS, 'Sakura Server read-epoch mutation controls changed')
        if name == 'AzureStructuredReadAdmission':
            require(model['mutants'] == AZURE_STRUCTURED_READ_MUTATIONS, 'Azure structured read mutation controls changed')
        if name in BATTLE_INTEGRATION_MUTATIONS:
            require(model['mutants'] == BATTLE_INTEGRATION_MUTATIONS[name], 'Battle integration mutation controls changed')
        if name == 'AzureBlobRowDownload':
            require(model['mutants'] == AZURE_BLOB_ROW_DOWNLOAD_CONTROLS,
                    'Azure Blob row download mutation controls changed')
        if name == 'S3MultipartConsolePaging':
            require(model['mutants'] == S3_LISTPARTS_MUTATIONS, 'ListParts paging mutation controls changed')
        if name == 'EC2InstanceStackConsole':
            require(model['mutants'] == EC2INSTANCESTACKCONSOLE_MUTATIONS, 'EC2 instance stack console controls changed')
        if name == 'S3MultipartPartReceipt':
            require(model['mutants'] == S3_PART_RECEIPT_MUTATIONS, 'S3 part receipt mutation controls changed')
    require(BASE_MODELS <= ids, 'a required existing model was removed')
    actual = {p.relative_to(root).as_posix() for suffix in ('*.tla', '*.cfg') for p in (root / 'formal').glob(suffix)}
    require(actual == files, 'unregistered or missing model/config artifact')
    registry['_checksum'] = checksum[0]
    registry['_digest'] = digest(registry_path.read_bytes())
    return registry


_MUTANTS = {}


def apply_mutant(source, name, mutant):
    # load_registry re-applies every mutant on each call; the result depends only on these inputs.
    key = (source, name, repr(mutant))
    if key not in _MUTANTS:
        if len(_MUTANTS) > 20000:
            _MUTANTS.clear()
        _MUTANTS[key] = _apply_mutant(source, name, mutant)
    return _MUTANTS[key]


def _apply_mutant(source, name, mutant):
    require(isinstance(mutant['edits'], list) and mutant['edits'], 'empty mutation')
    changed = source
    for edit in mutant['edits']:
        require(set(edit) == {'old', 'new', 'count'}, 'invalid mutation edit')
        old, new, count = edit['old'], edit['new'], edit['count']
        require(isinstance(old, str) and isinstance(new, str) and old and old != new and type(count) is int and count > 0, 'mutation must change a nonempty exact anchor')
        require(changed.count(old) == count, f'mutation anchor count mismatch: {name}/{mutant["id"]}')
        changed = changed.replace(old, new)
    require(changed != source, 'mutation did not change model behavior')
    module = name + '_' + mutant['id']
    changed, count = re.subn(r'\bMODULE\s+' + re.escape(name) + r'\b', 'MODULE ' + module, changed)
    require(count == 1, 'mutant module rename failed')
    return module, changed


def validate_result(returncode, text, expected=None):
    if expected is None:
        require(returncode == 0 and 'No error has been found' in text, 'TLC baseline did not complete successfully')
    else:
        require(returncode == 12 and f'Invariant {expected} is violated' in text, 'mutation did not produce its required invariant counterexample')


# Motivation for each security selection is an explicit checked property, not
# a model's name or a judgment about implementation/refinement coverage.
SECURITY_PROPERTIES = {
    'AWSServiceRouting': {'Authenticated', 'AuthorizedSource'},
    'BrowserSessions': {'RevokedCookiesDenied', 'NoRawSDKCookie'},
    'DelegatedRoleRouting': {'ExactLiveGrant', 'NoFallback'},
    'IAMBuiltinPinTransaction': {'AdmissionSound', 'PinPreserved'},
    'IAMConditionEvaluation': {'TrustedContextRequired', 'ExplicitDenyPrecedence'},
    'KMSRoleGrantLifecycle': {'GrantToLiveRole', 'ExplicitDenyWins'},
    'LambdaExecutionRoleBridge': {'NoCallerEscalation', 'CanceledNotDispatched'},
    'SecretsDisclosureChannels': {'DeniedNoRaw', 'MetadataLogErrorRedacted'},
    'STSSessionLifecycle': {'IssueRequiresAllGuards', 'UseRequiresAllGuards'},
}


def profile_models(registry, profile):
    require(profile in ('full', 'security'), 'invalid formal profile')
    if profile == 'full':
        return registry['models']
    selected = [model for model in registry['models'] if model['id'] in SECURITY_PROPERTIES]
    require({model['id'] for model in selected} == set(SECURITY_PROPERTIES),
            'required security model missing')
    for model in selected:
        required = SECURITY_PROPERTIES[model['id']]
        require(required <= set(model['properties']), 'security property missing: ' + model['id'])
        require(required <= {case['expect_invariant'] for case in model['mutants']},
                'required security counterexample missing: ' + model['id'])
    return selected


def exact_head_inputs(root):
    """Reject dirty index/tree and undeclared executable/model inputs for merge evidence."""
    root = Path(root)
    def git(*args):
        result = subprocess.run(['git', '-C', str(root), *args], capture_output=True, check=False)
        require(result.returncode == 0, 'immutable HEAD input check failed')
        return result.stdout
    head = git('rev-parse', '--verify', 'HEAD^{commit}').decode().strip()
    git('diff', '--quiet', 'HEAD', '--')
    git('diff', '--cached', '--quiet', 'HEAD', '--')
    require(not git('ls-files', '--others', '--exclude-standard', '-z'), 'untracked files cannot be merge evidence')
    ignored = git('ls-files', '--others', '--ignored', '--exclude-standard', '-z').decode().split('\0')
    require(not any(p and (p.startswith('formal/') or p.startswith('scripts/') and not p.endswith('.md')) for p in ignored), 'ignored model/policy input cannot be merge evidence; use an external Python cache')
    tracked = {}
    for entry in git('ls-tree', '-r', '-z', head).split(b'\0'):
        if not entry:
            continue
        descriptor, name = entry.split(b'\t', 1)
        mode, kind, oid = descriptor.split()
        tracked[name.decode()] = (mode, kind, oid)
    registry = load_json(git('show', head + ':formal/models.json'))
    scope = {p for model in registry['models'] for p in model['source_scope']}
    module_inputs = {'go.mod', 'go.sum'}
    require(module_inputs <= tracked.keys(), 'module/checksum inputs must exist in immutable HEAD')
    paths = {p for p in tracked if p.startswith(('formal/', 'scripts/', '.github/')) or p == 'Makefile' or p in scope or p in module_inputs}
    content, hashes = {}, {}
    # Read precisely the same immutable blob IDs as per-path git show, but do
    # not start thousands of Git processes twice on every PR.
    with subprocess.Popen(['git', '-C', str(root), 'cat-file', '--batch'],
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE) as reader:
        try:
            for path in sorted(paths):
                mode, kind, oid = tracked[path]
                require(kind == b'blob', 'immutable input must be a Git blob: ' + path)
                reader.stdin.write(oid + b'\n')
                reader.stdin.flush()
                header = reader.stdout.readline().split()
                require(len(header) == 3 and header[:2] == [oid, b'blob'] and header[2].isdigit(),
                        'immutable Git blob unavailable: ' + path)
                size = int(header[2])
                expected = reader.stdout.read(size)
                require(len(expected) == size and reader.stdout.read(1) == b'\n',
                        'incomplete immutable Git blob: ' + path)
                actual_path = asset(root, path)
                if path in module_inputs:
                    require(mode == b'100644', 'module input HEAD mode must be regular nonexecutable: ' + path)
                    current_mode = actual_path.lstat().st_mode
                    require(stat.S_ISREG(current_mode) and not current_mode & 0o111, 'module input working mode must be regular nonexecutable: ' + path)
                actual = actual_path.read_bytes()
                require(actual == expected, 'working input differs from HEAD: ' + path)
                content[path], hashes[path] = expected, digest(expected)
        finally:
            reader.stdin.close()
            reader.stdout.close()
            require(reader.wait() == 0, 'immutable Git object reader failed')
    return {'head': head, 'content': content, 'hashes': hashes}


def run_suite(root, jar, reports, registry_path='formal/models.json', timeout=60, merge_gate=False, shard=None, profile='full'):
    root, reports = Path(root), Path(reports)
    reports.mkdir(parents=True, exist_ok=True)
    evidence = {'kind': 'bounded-tlc-not-go-refinement', 'profile': profile, 'success': False, 'runs': []}
    try:
        if shard is not None:
            # A shard runs every count-th case in registry order, so heavy models spread out.
            require(type(shard[0]) is int and type(shard[1]) is int and 0 <= shard[0] < shard[1], 'invalid formal shard')
            evidence['shard'] = {'index': shard[0], 'count': shard[1]}
        snapshot = exact_head_inputs(root) if merge_gate else None
        registry = load_registry(root, registry_path)
        validate_guesttcp_module_pins(root, snapshot['content'] if snapshot else None)
        if snapshot:
            require(registry['_digest'] == digest(snapshot['content'][registry_path]), 'registry changed during input verification')
            require(registry['_checksum'] == snapshot['content'][registry['tool']['checksum_file']].decode().split()[0], 'checksum changed during input verification')
            evidence.update(input_mode='immutable-head', head_sha=snapshot['head'], input_sha256=snapshot['hashes'])
        else:
            evidence['input_mode'] = 'working-tree-specification-only-not-merge-evidence'
        print('Formal input mode: ' + evidence['input_mode'])
        jar = Path(jar)
        require(jar.is_file() and jar.stat().st_size > 0, 'missing TLC jar')
        jar_bytes = jar.read_bytes()
        require(digest(jar_bytes) == registry['_checksum'], 'TLC jar checksum mismatch')
        java = shutil.which('java')
        require(java is not None, 'Java tool is unavailable')
        evidence.update(tool_version=registry['tool']['version'], tool_sha256=registry['_checksum'], registry_sha256=registry['_digest'])
        with tempfile.TemporaryDirectory(prefix='tcsim-tlc-') as directory:
            temp = Path(directory)
            pinned_jar = temp / 'tla2tools.jar'
            pinned_jar.write_bytes(jar_bytes)
            position = -1
            for model in profile_models(registry, profile):
                source = snapshot['content'][model['model']].decode() if snapshot else asset(root, model['model']).read_text()
                config = snapshot['content'][model['config']].decode() if snapshot else asset(root, model['config']).read_text()
                cases = [(model['id'], source, None)] + [(*apply_mutant(source, model['id'], m), m['expect_invariant']) for m in model['mutants']]
                for name, candidate, expected in cases:
                    position += 1
                    if shard is not None and position % shard[1] != shard[0]:
                        continue
                    tla, cfg = temp / (name + '.tla'), temp / (name + '.cfg')
                    tla.write_text(candidate)
                    cfg.write_text(config)
                    # This allocation-heavy family needs two bounded TLC workers;
                    # exhaustive states, exact controls and the 60s cap are unchanged.
                    # Other families remain serial until separately measured/reviewed.
                    workers = '2' if model['id'] == 'DynamoDBAdmission' else '1'
                    command = [java, '-cp', str(pinned_jar), 'tlc2.TLC', '-workers', workers, '-metadir', str(temp / (name + '-states')), '-config', str(cfg), str(tla)]
                    started = time.monotonic()
                    try:
                        result = subprocess.run(command, capture_output=True, text=True, timeout=timeout, check=False, cwd=temp)
                    except (OSError, subprocess.TimeoutExpired) as error:
                        # TimeoutExpired can retain bytes even with text=True.
                        # Keep exact partial streams separately; never log the
                        # exception message/command/environment as diagnostics.
                        failure = {'model': model['id'], 'case': name, 'success': False,
                                   'exception_type': type(error).__name__,
                                   'exit_code': None,
                                   'exit_code_status': 'unavailable_from_process_exception',
                                   'errno': getattr(error, 'errno', None),
                                   'timeout_seconds': getattr(error, 'timeout', None),
                                   'deadline_seconds': timeout,
                                   'elapsed_seconds': time.monotonic() - started,
                                   'model_sha256': digest(candidate.encode()),
                                   'config_sha256': digest(config.encode())}
                        evidence['failure'] = failure
                        for channel in ('stdout', 'stderr'):
                            output = getattr(error, channel, None)
                            raw = output if isinstance(output, bytes) else output.encode('utf-8', errors='surrogatepass') if isinstance(output, str) else b''
                            filename = name + '.failure.' + channel + '.bin'
                            stream = {'path': filename, 'sha256': digest(raw),
                                      'bytes': len(raw), 'available': output is not None,
                                      'source_type': type(output).__name__, 'retained': False}
                            failure[channel] = stream
                            try:
                                (reports / filename).write_bytes(raw)
                                stream['retained'] = True
                            except OSError as diagnostic_error:
                                stream['write_error_type'] = type(diagnostic_error).__name__
                                stream['write_errno'] = diagnostic_error.errno
                        try:
                            (reports / (name + '.failure.json')).write_text(json.dumps(failure, indent=2) + '\n')
                        except OSError as diagnostic_error:
                            failure['metadata_write_error_type'] = type(diagnostic_error).__name__
                            failure['metadata_write_errno'] = diagnostic_error.errno
                        raise GateError('TLC could not finish: ' + name) from error
                    text = result.stdout + result.stderr
                    (reports / (name + '.txt')).write_text(text)
                    run = {'model': model['id'], 'case': name, 'expected_violation': expected, 'exit_code': result.returncode, 'model_sha256': digest(candidate.encode()), 'config_sha256': digest(config.encode()), 'bounds': model['bounds'], 'limits': model['limits'], 'success': False}
                    evidence['runs'].append(run)
                    validate_result(result.returncode, text, expected)
                    run['success'] = True
                    print(name + ': ' + ('bounded invariants hold' if expected is None else 'required counterexample observed'))
            if shard is None or shard[0] == 0:
                from formal_seed_replay import run_seed_replays
                run_seed_replays(root, registry, snapshot, temp, pinned_jar, java,
                                 reports, timeout, evidence, require, validate_result)
        if snapshot:
            after = exact_head_inputs(root)
            require(after['head'] == snapshot['head'] and after['hashes'] == snapshot['hashes'], 'HEAD/policy/model inputs changed while TLC was running')
        evidence['success'] = True
        return evidence
    except (GateError, OSError, KeyError, TypeError) as error:
        evidence['error'] = str(error)
        raise GateError(str(error)) from error
    finally:
        (reports / 'evidence.json').write_text(json.dumps(evidence, indent=2) + '\n')


def combine_shards(root, evidence_paths, reports, registry_path='formal/models.json', profile='full'):
    """Accept shard evidence only if together it is one full merge-gate run of this HEAD."""
    from formal_seed_replay import SPECS
    root, reports = Path(root), Path(reports)
    reports.mkdir(parents=True, exist_ok=True)
    combined = {'kind': 'bounded-tlc-not-go-refinement', 'profile': profile, 'success': False, 'runs': []}
    try:
        snapshot = exact_head_inputs(root)
        registry = load_registry(root, registry_path)
        require(registry['_digest'] == digest(snapshot['content'][registry_path]), 'registry changed during input verification')
        try:
            shards = [json.loads(Path(path).read_text()) for path in evidence_paths]
        except (OSError, ValueError) as error:
            raise GateError('unreadable formal shard evidence') from error
        count = len(shards)
        require(count > 0 and all(isinstance(s, dict) and isinstance(s.get('shard'), dict) for s in shards), 'missing formal shard evidence')
        require(sorted(s['shard'].get('index') for s in shards) == list(range(count)) and all(s['shard'].get('count') == count for s in shards),
                'formal shards are missing, repeated or from another layout')
        order = []
        for model in profile_models(registry, profile):
            source = snapshot['content'][model['model']].decode()
            order += [model['id']] + [apply_mutant(source, model['id'], m)[0] for m in model['mutants']]
        for evidence in sorted(shards, key=lambda s: s['shard']['index']):
            index = evidence['shard']['index']
            require(evidence.get('profile', 'full') == profile, 'formal shard checked a different profile')
            require(evidence.get('success') is True and evidence.get('input_mode') == 'immutable-head', 'formal shard did not pass in merge mode')
            require(evidence.get('head_sha') == snapshot['head'] and evidence.get('input_sha256') == snapshot['hashes']
                    and evidence.get('registry_sha256') == registry['_digest'] and evidence.get('tool_sha256') == registry['_checksum'],
                    'formal shard checked other inputs')
            runs = evidence.get('runs')
            require(isinstance(runs, list) and all(isinstance(r, dict) and r.get('success') is True for r in runs), 'formal shard recorded a failed run')
            require([r.get('case') for r in runs if r.get('kind') != 'seed-prefix-replay'] == order[index::count],
                    'formal shard runs do not match its share of cases')
            seeds = [r for r in runs if r.get('kind') == 'seed-prefix-replay']
            require(len(seeds) == (2 * len(SPECS) if index == 0 else 0), 'seed replays must run exactly once, in shard 0')
            combined['runs'] += runs
        after = exact_head_inputs(root)
        require(after['head'] == snapshot['head'] and after['hashes'] == snapshot['hashes'], 'HEAD/policy/model inputs changed while combining')
        combined.update(input_mode='immutable-head', head_sha=snapshot['head'], input_sha256=snapshot['hashes'], shards=count,
                        tool_version=registry['tool']['version'], tool_sha256=registry['_checksum'], registry_sha256=registry['_digest'])
        combined['success'] = True
        return combined
    except (GateError, OSError, KeyError, TypeError) as error:
        combined['error'] = str(error)
        raise GateError(str(error)) from error
    finally:
        (reports / 'evidence.json').write_text(json.dumps(combined, indent=2) + '\n')


def parse_shard(value):
    match = re.fullmatch(r'(\d+)/(\d+)', value)
    require(match is not None, 'shard must be INDEX/COUNT')
    index, count = int(match.group(1)), int(match.group(2))
    require(0 <= index < count, 'invalid formal shard')
    return index, count


def main():
    import argparse
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--registry', default='formal/models.json')
    parser.add_argument('--profile', choices=('full', 'security'), default='full')
    parser.add_argument('--reports', default='reports/formal')
    parser.add_argument('--merge-gate', action='store_true', help='require immutable HEAD inputs before/after TLC; required in CI')
    parser.add_argument('--shard', help='INDEX/COUNT: run only this deterministic share of the registered models')
    parser.add_argument('--combine', nargs='+', metavar='EVIDENCE', help='accept shard evidence files only as one full merge-gate run of HEAD')
    options = parser.parse_args()
    try:
        if options.combine:
            require(options.shard is None and not options.merge_gate, '--combine takes no other run options')
            combine_shards(Path.cwd(), options.combine, options.reports, options.registry, profile=options.profile)
            return
        require(bool(os.environ.get('TLA_JAR')), 'TLA_JAR must identify the pinned TLC jar')
        shard = parse_shard(options.shard) if options.shard is not None else None
        run_suite(Path.cwd(), os.environ['TLA_JAR'], options.reports, options.registry, merge_gate=options.merge_gate, shard=shard, profile=options.profile)
    except GateError as error:
        parser.exit(1, 'Formal validation failed: ' + str(error) + '\n')


# Independently fixed controls for the bounded local alarm transaction/evaluation scenarios.
BASE_MODELS.add('CloudWatchAlarmEvaluation')
BASE_INVARIANTS['CloudWatchAlarmEvaluation'] = {'AcknowledgedAtomic', 'FreshIdentity', 'PeerFrame', 'NoStagedPublish', 'TypeOK', 'MeasuredValueExact', 'RefusedFrame', 'ActualSampleState', 'UpdatePreservesState', 'DeleteKeepsSamples', 'InitialState'}
REQUIRED_MUTANTS['CloudWatchAlarmEvaluation'] = {'AdmitCanceledWrite', 'AdmitDeniedWrite', 'AdoptOldAlarmState', 'DeduplicateObservations', 'DeleteMetricSamples', 'EvaluateDeniedRead', 'FabricateAlarm', 'IgnoreMetricScope', 'IgnoreUnit', 'IncludeEndBoundary', 'IncludeOldWindow', 'InventMeasuredZero', 'MaximumUsesMinimum', 'MinimumUsesMaximum', 'MutatePeer', 'PublishBeforeCommit', 'PublishFailedSamples', 'ResetStateOnUpdate', 'ReuseRetiredIdentity', 'SeparateSampleFromState', 'SumUsesAverage', 'ThresholdEqualityWrong', 'UnweightedAverage'}
REQUIRED_SOURCE_SCOPES['CloudWatchAlarmEvaluation'] = {'internal/server/server.go', 'internal/aws/cloudwatchmetrics/store.go', 'internal/aws/cloudwatch_metrics_gateway.go', 'internal/aws/cloudwatchmetrics/alarm_store.go', 'internal/aws/cloudwatchmetrics/http.go', 'internal/aws/cloudwatchmetrics/alarm_form.go', 'internal/aws/cloudwatchmetrics/alarm_http.go'}

BASE_MODELS.add('ECRTagMutabilitySetting')
BASE_INVARIANTS['ECRTagMutabilitySetting'] = {
    'TypeOK',
    'DarkHostRemainsDark',
    'OnlyPlainSelection',
    'RequestAllowed',
    'CurrentExactVersion',
    'AtomicWriteOnlyOneSetting',
    'NoWritesOnRefusal',
    'StaleDiscardsDraft',
    'PrivateReceiptIsFresh',
    'VerifiedNeedsPrivateAndNative',
    'CurrentViewOnly',
}
REQUIRED_MUTANTS['ECRTagMutabilitySetting'] = {
    'ExposeDarkHost',
    'RouteOnDarkHost',
    'IssueFilteredVersion',
    'IgnoreTransport',
    'IgnoreWriteIAM',
    'IgnoreEditorLifetime',
    'IgnoreTarget',
    'IgnoreIncarnation',
    'IgnoreRevision',
    'WriteOnStale',
    'ChangePeerRow',
    'RetainStaleDraft',
    'AcceptReusedReplyTag',
    'AckIsVerification',
    'AcceptWrongReadback',
    'PublishRetiredView',
}
REQUIRED_SOURCE_SCOPES['ECRTagMutabilitySetting'] = {
    'cmd/simulator/main.go',
    'internal/aws/catalog/ecr_tag_mutability.go',
    'internal/server/ecr_tag_mutability.go',
    'internal/server/ecr_tag_mutability_standalone.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/ecr-tag-mutability.jsx',
    'tools/console/src/ecr-tag-mutability.mjs',
    'tools/console/src/main.jsx',
}

BASE_MODELS.add('StandaloneAccountProfile')
BASE_INVARIANTS['StandaloneAccountProfile'] = {
    'TypeOK',
    'CreationHistory',
    'FailedWriteFrame',
    'NameOnly',
    'CompleteReplacement',
    'OneAlternate',
    'LocalRead',
    'PrivateRead',
    'PeerFrame',
}
REQUIRED_MUTANTS['StandaloneAccountProfile'] = {
    'MutateWithoutPolicySnapshot',
    'AssignCreationDateOnUpgrade',
    'LoseFreshCreationDate',
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'CommitInvalidInput',
    'CommitAfterStorageFailure',
    'LoseNameChange',
    'RetainOptionalContactField',
    'DeleteSiblingContact',
    'LeakForeignProfile',
    'ReturnInitialName',
    'AlterPeerOnReopen',
}
REQUIRED_SOURCE_SCOPES['StandaloneAccountProfile'] = {
    'internal/aws/catalog/store.go',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'internal/aws/catalog/standalone_account.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'tools/console/src/account-profile.jsx',
    'tools/console/src/catalog.jsx',
}


# Data Exchange S3 asset jobs: atomic transfer, read-only finalized revisions and Region isolation.
BASE_MODELS.add('DataExchangeAssets')
BASE_INVARIANTS['DataExchangeAssets'] = {
    'TypeOK',
    'FailedJobStoresNothing',
    'CompletedAddsOne',
    'SnapshotKeepsBytes',
    'FinalizedReadOnly',
    'ExportAtomic',
    'ExportCopiesAsset',
    'DeniedExportWritesNothing',
}
REQUIRED_MUTANTS['DataExchangeAssets'] = {
    'ImportDespiteDeny',
    'CommitAfterStorageFailure',
    'CompleteWithoutStoring',
    'AliasLiveSource',
    'ImportIntoFinalizedRevision',
    'PartialExport',
    'ExportLiveSource',
    'IgnoreDestinationDeny',
}
REQUIRED_SOURCE_SCOPES['DataExchangeAssets'] = {
    'internal/aws/catalog/dataexchange_assets.go',
    'internal/aws/catalog/dataexchange_assets_test.go',
    'internal/aws/dataexchange_s3.go',
    'internal/aws/dataexchange_s3_test.go',
    'internal/aws/catalog/services_analytics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/dataexchange.json',
    'internal/server/server.go',
    'tools/console/src/dataexchange-assets.jsx',
    'tools/console/src/dataexchange-assets.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'test/e2e/dataexchange_assets.py',
    'test/e2e/dataexchange_scalar.py',
    'test/console/dataexchange_assets_browser.cjs',
    'test/e2e/catalog_fixtures/dataexchange.json',
}


# re:Post Private administrator and role changes: authorization, existence and cascade.
BASE_MODELS.add('RePostAccessBoundary')
BASE_INVARIANTS['RePostAccessBoundary'] = {
    'TypeOK',
    'OnlyAuthorizedWrite',
    'RolesBelongToASpace',
}
REQUIRED_MUTANTS['RePostAccessBoundary'] = {
    'RevokeWithoutAuthorization',
    'GrantWithoutAuthorization',
    'GrantMissingSpace',
    'DeleteKeepsRoles',
}
REQUIRED_SOURCE_SCOPES['RePostAccessBoundary'] = {
    'internal/aws/catalog/services_business.go',
    'internal/aws/catalog/services_business_test.go',
    'internal/aws/catalog/repostspace_access.go',
    'internal/aws/catalog/repostspace_access_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/repostspace.json',
    'test/e2e/catalog_fixtures/repostspace.json',
    'test/e2e/repostspace_access.py',
}


BASE_MODELS.add('SecurityIRCases')
BASE_INVARIANTS['SecurityIRCases'] = {
    'TypeOK',
    'FailedWriteFrame',
    'QuotaBound',
    'CreateNeedsActiveMembership',
    'ClosedIsFinal',
    'DocumentedTransitions',
    'CloseIsClosed',
    'PeerFrame',
}
REQUIRED_MUTANTS['SecurityIRCases'] = {
    'AcceptAwsResolver',
    'IgnoreExplicitDenyOnCreate',
    'CreateWithoutMembershipCheck',
    'ExceedActiveQuota',
    'ReuseClosedIdentifier',
    'CommitInvalidInput',
    'CommitAfterStorageFailure',
    'AcceptUndocumentedTransition',
    'ReopenClosedCase',
    'CloseWithoutClosing',
    'AlterPeerOnClose',
    'AcceptUndocumentedTransitionEverywhere',
}
REQUIRED_SOURCE_SCOPES['SecurityIRCases'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/security-ir.json',
    'internal/aws/catalog/protocol.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/securityir_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_security2.go',
    'internal/aws/catalog/spec.go',
    'internal/aws/catalog/value.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/security-ir.json',
    'test/e2e/securityir_console.py',
    'test/e2e/securityir_cases.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/security-ir-cases.jsx',
    'tools/console/src/security-ir-cases.mjs',
    'tools/console/test/security-ir-cases.test.mjs',
}

BASE_MODELS.add('XRayTraceStore')
BASE_INVARIANTS['XRayTraceStore'] = {
    'TypeOK',
    'RefusedFrame',
    'FullFrame',
    'StoredDocument',
    'RegionFrame',
    'SegmentCap',
    'TraceCap',
    'NoExpiredRead',
    'PrivateRead',
    'RegionRead',
    'DefaultRule',
    'RuleCap',
}
REQUIRED_MUTANTS['XRayTraceStore'] = {
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'StoreInvalidDocument',
    'StoreOutsideWindow',
    'CommitAfterStorageFailure',
    'PruneOnRefusedRequest',
    'ExceedSegmentCap',
    'ExceedTraceCap',
    'EvictToMakeRoom',
    'RefuseReplacementAtCap',
    'KeepOldSegmentOnResend',
    'WriteOtherRegion',
    'PruneOtherRegion',
    'ReturnExpiredTrace',
    'ReadWithoutPermission',
    'ReadOtherRegion',
    'StartWithoutDefaultRule',
    'DeleteDefaultRule',
    'ExceedRuleLimit',
}
REQUIRED_SOURCE_SCOPES['XRayTraceStore'] = {
    'internal/aws/catalog/xray_traces.go',
    'internal/aws/catalog/xray_sampling.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/store.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/xray.json',
    'internal/aws/catalog/xray_traces_test.go',
    'internal/aws/catalog/xray_sampling_test.go',
    'internal/aws/catalog/services_ops_test.go',
    'test/e2e/xray_traces.py',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/xray.json',
    'tools/console/src/xray-traces.jsx',
    'tools/console/src/xray-traces.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/xray-traces.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('GlacierArchiveJobs')
BASE_INVARIANTS['GlacierArchiveJobs'] = {
    'TypeOK',
    'RefusalFrame',
    'OutputOnlyFromHeldJob',
    'PopulatedVaultKept',
    'RetrievalNeedsArchive',
    'JobsKeepTheirCopy',
    'IdempotentCreate',
    'InventoryCurrent',
    'DeletedVaultIsEmpty',
    'PeerFrame',
}
REQUIRED_MUTANTS['GlacierArchiveJobs'] = {
    'CreateVaultWhenDenied',
    'StoreDeniedUpload',
    'StoreInvalidUpload',
    'StoreUploadAfterStorageFailure',
    'DeleteArchiveWhenDenied',
    'StartJobWhenDenied',
    'StartJobWithRefusedParameters',
    'DeleteVaultWhenDenied',
    'ReadWhenDenied',
    'ReadMissingJob',
    'ReadRunningJob',
    'ReadExpiredJob',
    'DeleteVaultHoldingArchives',
    'DeleteVaultBeforeInventory',
    'RetrieveMissingArchive',
    'DeleteArchiveEmptiesItsJob',
    'CreateVaultClearsArchives',
    'UploadKeepsInventoryCurrent',
    'DeleteArchiveKeepsInventoryCurrent',
    'InventoryJobKeepsOldList',
    'UploadWithoutVault',
    'DeleteVaultKeepsItsJobs',
    'DeleteVaultKeepsItsInventoryDate',
    'WriteReachesPeerRegion',
}
REQUIRED_SOURCE_SCOPES['GlacierArchiveJobs'] = {
    'internal/aws/catalog/glacier_archives.go',
    'internal/aws/catalog/glacier_archives_test.go',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/protocol.go',
    'internal/aws/catalog/spec.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/rest_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/glacier.json',
    'internal/aws/glacier_s3_separation_test.go',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/glacier.json',
    'test/e2e/glacier_archives.py',
    'tools/console/src/glacier-jobs.jsx',
    'tools/console/src/glacier-jobs.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/glacier-jobs.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('PrivateCALifecycle')
BASE_INVARIANTS['PrivateCALifecycle'] = {
    'TypeOK',
    'ActiveIssuer',
    'RootSelfIssue',
    'ProvenRequester',
    'UniqueSerials',
    'ActiveOwnsCertificate',
    'RevokedStays',
    'RevokedWereIssued',
    'RevokeFrame',
    'DeleteRemovesKey',
    'DeleteOnlyInactive',
    'LegacyNeverSigns',
    'RefusalFrame',
}
REQUIRED_MUTANTS['PrivateCALifecycle'] = {
    'IssueWhilePending',
    'IssueWhileDisabled',
    'RootTemplateOnSubordinate',
    'RootTemplateAfterImport',
    'RootTemplateForOtherKey',
    'SignUnprovenRequest',
    'ReuseSerialNumber',
    'LegacyAuthoritySigns',
    'ImportOtherKey',
    'ImportUnverifiedChain',
    'ImportNonAuthorityCertificate',
    'ImportSelfSignedAsSubordinate',
    'ImportWithoutKey',
    'ActivateWithoutCertificate',
    'RevokeUnissuedSerial',
    'RevokeRootCertificate',
    'RevokeWhileDisabled',
    'RevokeTwice',
    'ForgetRevocationOnStatusChange',
    'KeepKeyAfterDelete',
    'KeepCertificatesAfterDelete',
    'DeleteActiveAuthority',
    'CreateUnsupportedConfiguration',
    'IssueAfterExplicitDeny',
    'ImportOnImplicitDeny',
    'RevokeAfterStorageFailure',
    'UpdateAfterExplicitDeny',
    'DeleteOnImplicitDeny',
}
REQUIRED_SOURCE_SCOPES['PrivateCALifecycle'] = {
    'internal/aws/catalog/acmpca_pki.go',
    'internal/aws/catalog/acmpca_pki_test.go',
    'internal/aws/catalog/services_security.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/acm-pca.json',
    'test/e2e/catalog_fixtures/acm-pca.json',
    'test/e2e/acmpca_local_pki.py',
    'test/console/private-ca.test.mjs',
    'tools/console/src/private-ca.jsx',
    'tools/console/src/private-ca.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('DSQLClusterPeering')
BASE_INVARIANTS['DSQLClusterPeering'] = {
    'TypeOK',
    'ProtectedNeverDeleted',
    'MutualActive',
    'RefusedFrame',
    'StaleFrame',
    'VersionMonotonic',
    'PolicyNeedsCluster',
}
REQUIRED_MUTANTS['DSQLClusterPeering'] = {
    'DeleteProtectedCluster',
    'LeaveWithoutThePeer',
    'ApplyDeniedRequest',
    'ApplyInvalidRequest',
    'CompleteOneSidedPeering',
    'PeerAcrossWitnesses',
    'RewitnessAfterPeering',
    'UnnameAfterPeering',
    'UpdateDuringDeletion',
    'DeletePeerAlone',
    'AcceptStalePut',
    'AcceptStaleDrop',
    'ResetVersionOnDrop',
    'KeepPolicyOfRemovedCluster',
    'PutWithoutCluster',
}
REQUIRED_SOURCE_SCOPES['DSQLClusterPeering'] = {
    'internal/aws/catalog/dsql_cluster.go',
    'internal/aws/catalog/dsql_policy.go',
    'internal/aws/catalog/dsql_cluster_test.go',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services_data_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/dsql.json',
    'internal/aws/kms_catalog_key.go',
    'internal/aws/kms_catalog_key_test.go',
    'internal/server/server.go',
    'internal/server/dsql_kms_composition_test.go',
    'test/e2e/dsql_clusters.py',
    'test/e2e/catalog_fixtures/dsql.json',
    'tools/console/src/dsql-cluster.jsx',
    'tools/console/src/dsql-cluster.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/dsql-cluster.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('PCSClusterLifecycle')
BASE_INVARIANTS['PCSClusterLifecycle'] = {
    'TypeOK',
    'OneCreating',
    'ChildNeedsCluster',
    'CapRespected',
    'AdmittedIntoActive',
    'UpdatedSettled',
    'RefusedFrame',
}
REQUIRED_MUTANTS['PCSClusterLifecycle'] = {
    'SecondCreatingCluster',
    'AdmitIntoCreatingCluster',
    'CreateBeyondNodeCount',
    'UpdateBeyondNodeCount',
    'UpdateClusterWhileChildCreating',
    'DeleteClusterWithGroup',
    'RefusedFrameNotKept',
}
REQUIRED_SOURCE_SCOPES['PCSClusterLifecycle'] = {
    'internal/aws/catalog/pcs_lifecycle.go',
    'internal/aws/catalog/pcs_slurm.go',
    'internal/aws/catalog/pcs_jobs.go',
    'internal/aws/catalog/pcs_jobs_test.go',
    'internal/aws/catalog/container_programs.go',
    'test/e2e/pcs_slurm_jobs.py',
    'internal/aws/catalog/pcs_lifecycle_helpers_test.go',
    'internal/aws/catalog/pcs_references_test.go',
    'internal/aws/catalog/pcs_availability.go',
    'internal/aws/catalog/pcs_availability_test.go',
    'internal/aws/catalog/pcs_authorization_test.go',
    'internal/aws/catalog/pcs_queue_contract_test.go',
    'internal/aws/catalog/pcs_queue_references_test.go',
    'internal/aws/catalog/pcs_saved_identity_refusal_test.go',
    'internal/aws/catalog/pcs_transaction_context_test.go',
    'internal/aws/catalog/pcs_legacy_fixture_test.go',
    'internal/aws/catalog/engine_test.go',
    'internal/aws/catalog/services_compute3.go',
    'internal/aws/catalog/services_compute3_test.go',
    'internal/aws/catalog/spec.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/pcs.json',
    'internal/aws/pcs_references.go',
    'internal/aws/pcs_references_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/pcs.json',
    'tools/console/src/pcs-cluster.jsx',
    'tools/console/src/pcs-cluster.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/pcs-cluster.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'test/e2e/pcs_queue_associations.py',
}

BASE_MODELS.add('ARCSafetyRules')
BASE_INVARIANTS['ARCSafetyRules'] = {
    'TypeOK',
    'RefusedFrame',
    'AtomicApply',
    'AssertionGuard',
    'GateGuard',
    'WaitGuard',
}
REQUIRED_MUTANTS['ARCSafetyRules'] = {
    'SkipAssertionRule',
    'OverrideAssertionOpensGate',
    'SkipGatingRule',
    'IgnoreWaitPeriod',
    'ForgetWaitOnRestart',
    'ApplyRefusedUpdate',
    'ChangeSiblingControl',
}
REQUIRED_SOURCE_SCOPES['ARCSafetyRules'] = {
    'internal/aws/catalog/arc.go',
    'internal/aws/catalog/arc_cluster.go',
    'internal/aws/catalog/arc_rules.go',
    'internal/aws/catalog/arc_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/services_network.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/route53-recovery-cluster.json',
    'internal/aws/catalog/models/route53-recovery-control-config.json',
    'test/e2e/arc_console_runs.py',
    'test/e2e/arc_failover.py',
    'test/e2e/catalog_fixtures/route53-recovery-cluster.json',
    'test/e2e/catalog_fixtures/route53-recovery-control-config.json',
}

BASE_MODELS.add('DlmScheduleEvaluation')
BASE_INVARIANTS['DlmScheduleEvaluation'] = {
    'TypeOK',
    'StrictlyFuture',
    'DisabledListsNothing',
    'CompleteEvaluation',
    'RefusedStoresNothing',
    'DeleteLeavesNothing',
    'StepExpansion',
}
REQUIRED_MUTANTS['DlmScheduleEvaluation'] = {
    'IncludeOccurrenceAtClock',
    'EvaluateDisabledPolicy',
    'DropFutureOccurrence',
    'StoreRefusedPolicy',
    'DeleteKeepsRow',
    'CollapseUnitStep',
}
REQUIRED_SOURCE_SCOPES['DlmScheduleEvaluation'] = {
    'internal/aws/catalog/cron.go',
    'internal/aws/catalog/dlm_schedule.go',
    'internal/aws/catalog/services_management.go',
    'internal/server/dlm_schedule.go',
    'internal/server/server.go',
    'tools/console/src/dlm-schedules.jsx',
    'tools/console/src/dlm-schedules.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'test/e2e/dlm_schedule.py',
}
BASE_MODELS.add('CodeArtifactPackages')
BASE_INVARIANTS['CodeArtifactPackages'] = {
    'TypeOK',
    'ServedExactlyStored',
    'PublishFrame',
    'DisposedHasNoAssets',
    'DisposedStays',
    'UnfinishedOnlyPublishes',
    'NeverBackToUnfinished',
    'RevisionTracksChange',
}
REQUIRED_MUTANTS['CodeArtifactPackages'] = {
    'PublishToPublishedVersion',
    'OverwriteDifferentContent',
    'PublishOnDisposedVersion',
    'ReviveDisposedVersion',
    'UnfinishedToArchived',
    'DisposeKeepsAssets',
    'ServeArchivedAsset',
    'UpdateBumpsRevision',
    'PublishStatusFlipBumpsRevision',
    'PublishedBackToUnfinished',
    'DeleteKeepsAssets',
    'IdempotentRepublishBumpsRevision',
}
REQUIRED_SOURCE_SCOPES['CodeArtifactPackages'] = {
    'internal/aws/catalog/protocol.go',
    'internal/aws/catalog/codeartifact_packages.go',
    'internal/aws/catalog/codeartifact_packages_test.go',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/codeartifact.json',
    'test/e2e/catalog_fixtures/codeartifact.json',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/codeartifact_packages.py',
    'tools/console/src/codeartifact-packages.jsx',
    'tools/console/src/codeartifact-packages.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/codeartifact-packages.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('ImageBuilderLifecycle')
BASE_INVARIANTS['ImageBuilderLifecycle'] = {
    'TypeOK',
    'StatusMonotone',
    'CancelledIsFinal',
    'AvailableIsFinal',
    'DeleteNeedsTerminal',
    'TestsOffNeverTesting',
    'PeerFrame',
}
REQUIRED_MUTANTS['ImageBuilderLifecycle'] = {
    'TickBeyondBound',
    'RestartLifecycleOnTick',
    'ForgetCancellation',
    'CancelFinishedImage',
    'DeleteRunningImage',
    'PeerDeleteTouchesImage',
    'TestAlthoughDisabled',
    'CancelTouchesPeerRegion',
}
REQUIRED_SOURCE_SCOPES['ImageBuilderLifecycle'] = {
    'internal/aws/catalog/imagebuilder_build.go',
    'internal/aws/catalog/imagebuilder_image.go',
    'internal/aws/catalog/imagebuilder_build_test.go',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/imagebuilder.json',
    'formal/ImageBuilderLifecycle.tla',
    'formal/ImageBuilderLifecycle.cfg',
    'test/e2e/catalog_fixtures/imagebuilder.json',
    'test/e2e/imagebuilder_build.py',
    'test/e2e/imagebuilder_teams.py',
}

BASE_MODELS.add('VerifiedPermissionsDecision')
BASE_INVARIANTS['VerifiedPermissionsDecision'] = {
    'TypeOK',
    'RefusedStoresNothing',
    'ForbidOverridesPermit',
    'AllowNeedsSatisfiedPermit',
    'DefaultDeny',
    'DeterminingPoliciesSatisfied',
    'ErrorsNeverDetermine',
    'ErrorsReported',
    'ForbidsDetermine',
}
REQUIRED_MUTANTS['VerifiedPermissionsDecision'] = {
    'PermitOverridesForbid',
    'DefaultAllow',
    'ErroringPermitDetermines',
    'StoreRefusedPolicy',
    'DefaultDenyNamesPolicies',
    'ForbidIgnoresSatisfaction',
    'ErrorsNotReported',
    'ForbidDenialUnnamed',
}
REQUIRED_SOURCE_SCOPES['VerifiedPermissionsDecision'] = {
    'internal/aws/catalog/verifiedpermissions.go',
    'internal/aws/catalog/verifiedpermissions_cedar.go',
    'internal/aws/catalog/services_security.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'tools/console/src/verified-permissions.jsx',
    'tools/console/src/verified-permissions.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('PollyLexicons')
BASE_INVARIANTS['PollyLexicons'] = {
    'TypeOK',
    'MigrationComplete',
    'LegacyMoved',
    'DerivedAttributes',
    'RegionFrame',
    'LexiconCap',
    'RefusedFrame',
    'NoSynthesis',
}
REQUIRED_MUTANTS['PollyLexicons'] = {
    'PutIgnoringDeny',
    'PutInvalidLexicon',
    'PutAfterStorageFailure',
    'PutBeyondLexiconCap',
    'StaleAttributesOnReplace',
    'DeleteKeepsAttributes',
    'DeleteIgnoringDeny',
    'SynthesizeProducesAudio',
    'WriteReachesOtherRegion',
    'MigrationKeepsLegacyRows',
    'MigrationDropsRows',
}
REQUIRED_SOURCE_SCOPES['PollyLexicons'] = {
    'internal/aws/catalog/polly_lexicons.go',
    'internal/aws/catalog/polly_voices.go',
    'internal/aws/catalog/services_ml.go',
    'internal/aws/catalog/engine.go',
    'tools/console/src/polly-lexicons.jsx',
    'tools/console/src/polly-lexicons.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('IncidentManagerRecords')
BASE_INVARIANTS['IncidentManagerRecords'] = {
    'TypeOK',
    'NeedsReplicationSet',
    'OneOpenPerDedupe',
    'FailedWriteFrame',
    'AbsorbedStartChangesNothing',
    'ResolvedStaysResolved',
    'DeleteClearsAllData',
    'ProtectionSurvivesDelete',
    'EventsNeedIncident',
}
REQUIRED_MUTANTS['IncidentManagerRecords'] = {
    'StartWithoutReplicationSet',
    'SkipDeduplication',
    'AllowReopenAsSuccess',
    'DeleteProtectedSet',
    'KeepDataWhenSetDeleted',
    'CommitRefusedStart',
    'ExceedEventBound',
}
REQUIRED_SOURCE_SCOPES['IncidentManagerRecords'] = {
    'internal/aws/catalog/ssm_incidents.go',
    'internal/aws/catalog/ssm_incidents_test.go',
    'internal/aws/catalog/ssm_incidents_start.go',
    'internal/aws/catalog/ssm_incidents_start_test.go',
    'internal/aws/catalog/ssm_contacts.go',
    'internal/aws/catalog/ssm_contacts_test.go',
    'internal/aws/catalog/models/ssm-contacts.json',
    'internal/server/incident_sink.go',
    'internal/server/incident_sink_test.go',
    'test/e2e/catalog_fixtures/ssm-contacts.json',
    'test/e2e/ssm_contacts.py',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/services_ops_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/ssm-incidents.json',
    'test/e2e/catalog_fixtures/ssm-incidents.json',
    'tools/console/src/incident-manager.jsx',
    'tools/console/src/incident-manager.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/incident-manager.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'internal/aws/catalog/openapi.go',
    'test/e2e/ssm_incidents_workflow.py',
    'test/e2e/ssm_incidents_console.cjs',
}

BASE_MODELS.add('ShieldProtectionGroups')
BASE_INVARIANTS['ShieldProtectionGroups'] = {
    'TypeOK',
    'ProtectionsNeedSubscription',
    'CreatedOnlyForExisting',
    'MembersAreProtected',
    'DeletedOnlyAfterTerm',
    'AutoRenewOnlyInWindow',
    'RefusedFrame',
    'ChangedOnlyWhileActive',
}
REQUIRED_MUTANTS['ShieldProtectionGroups'] = {
    'ProtectWithoutSubscription',
    'ProtectMissingResource',
    'CreateGroupWithoutSubscription',
    'DeleteSubscriptionEarly',
    'ArbitraryMembersWithoutProtection',
    'ChangeAutoRenewEarly',
    'ApplyDeniedRequest',
    'KeepProtectionsAfterSubscriptionDelete',
    'ProtectAfterTermEnded',
    'UpdateGroupAfterTermEnded',
    'CreateGroupAfterTermEnded',
}
REQUIRED_SOURCE_SCOPES['ShieldProtectionGroups'] = {
    'internal/aws/catalog/shield_attacks.go',
    'internal/aws/catalog/shield_attacks_test.go',
    'internal/server/operator_control.go',
    'internal/aws/catalog/shield_state.go',
    'internal/aws/catalog/shield_ops.go',
    'internal/aws/catalog/shield_settings.go',
    'internal/aws/catalog/shield_test.go',
    'internal/aws/catalog/services_security.go',
    'internal/aws/catalog/services_security_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/shield.json',
    'internal/aws/shield_resource.go',
    'internal/aws/shield_resource_test.go',
    'internal/server/server.go',
    'test/e2e/shield_subscription.py',
    'test/e2e/catalog_fixtures/shield.json',
    'tools/console/src/shield-subscription.jsx',
    'tools/console/src/shield-subscription.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/shield-subscription.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'test/e2e/aws_catalog_fixtures.py',
}

BASE_MODELS.add('ACMCertificates')
BASE_INVARIANTS['ACMCertificates'] = {
    'TypeOK',
    'KeyIffIssued',
    'PrivateNeedsActiveAuthority',
    'PublicNeverIssued',
    'PublicNeedsRecords',
    'ImportChecked',
    'GetOnlyIssued',
    'ExportOnlyPrivate',
    'DeleteRemovesKey',
    'RefusalFrame',
    'RenewOnlyExported',
    'RevokeOnlyExported',
    'NoRenewAfterRevoke',
    'ExportNeverRevoked',
}
REQUIRED_MUTANTS['ACMCertificates'] = {
    'IssueWithoutActiveAuthority',
    'IssueFromPendingAuthority',
    'PublicRequestHoldsKey',
    'PublicRequestIsSigned',
    'ValidateWithoutRecords',
    'ValidateEmailRequest',
    'ImportMismatchedKey',
    'ImportInvalidCertificate',
    'ImportEncryptedKey',
    'ImportWithoutKey',
    'GetPendingCertificate',
    'ExportImportedCertificate',
    'ExportPublicRequest',
    'ExportWithoutOptIn',
    'ExportWithoutEncryption',
    'KeepKeyAfterDelete',
    'RequestAfterExplicitDeny',
    'ImportOnImplicitDeny',
    'DeleteAfterStorageFailure',
    'RenewWithoutExport',
    'RevokeWithoutExport',
    'RenewFromInactiveAuthority',
    'RenewRevokedCertificate',
    'ExportRevokedCertificate',
}
REQUIRED_SOURCE_SCOPES['ACMCertificates'] = {
    'internal/aws/catalog/acm_certificates.go',
    'internal/aws/catalog/acm_certificates_test.go',
    'internal/aws/catalog/acm_validation.go',
    'internal/aws/catalog/services_security.go',
    'internal/aws/catalog/services_security_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/acm.json',
    'test/e2e/catalog_fixtures/acm.json',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/acm_certificates.py',
    'tools/console/test/acm-certificate.test.mjs',
    'tools/console/src/acm-certificate.jsx',
    'tools/console/src/acm-certificate.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('ResourceExplorerSearch')
BASE_INVARIANTS['ResourceExplorerSearch'] = {
    'TypeOK',
    'Stored',
    'RegionIsolation',
    'IndexedRegionsOnly',
    'FilterHonoured',
    'Complete',
    'NoIndexNoAnswer',
    'NoDisclosure',
    'UnsupportedRefused',
    'DefaultNeedsView',
    'SingleAggregator',
}
REQUIRED_MUTANTS['ResourceExplorerSearch'] = {
    'InventStoredResource',
    'LocalSeesEveryRegion',
    'AggregatorIgnoresIndex',
    'IgnoreViewFilter',
    'DropGlobalResources',
    'AnswerWithoutIndex',
    'DeniedStillAnswers',
    'AnswerUnsupportedQuery',
    'KeepDefaultAfterDelete',
    'AllowSecondAggregator',
}
REQUIRED_SOURCE_SCOPES['ResourceExplorerSearch'] = {
    'internal/aws/catalog/resource_explorer.go',
    'internal/aws/catalog/resource_explorer_query.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/resource-explorer-2.json',
    'formal/ResourceExplorerSearch.tla',
    'formal/ResourceExplorerSearch.cfg',
    'internal/aws/catalog/resource_explorer_test.go',
    'test/e2e/catalog_fixtures/resource-explorer-2.json',
    'test/e2e/resource_explorer_search.py',
    'internal/aws/catalog/resource_arn_formats.txt',
    'tools/resource-explorer-types/generate.py',
}

BASE_MODELS.add('SignerRevocation')
BASE_INVARIANTS['SignerRevocation'] = {
    'TypeOK',
    'KeyStable',
    'SignOnlyActive',
    'RevocationRecordKept',
    'RevokedOnlyFromActive',
    'RevokedStays',
    'EffectiveNotFuture',
    'EffectiveNeverLater',
    'FailedWriteFrame',
    'StatusMatchesState',
    'ExpiredNotShown',
}
REQUIRED_MUTANTS['SignerRevocation'] = {
    'RegenerateKeyPerSignature',
    'SignWithCanceledProfile',
    'OverwriteRevocationRecord',
    'RevokeCanceledProfile',
    'CancelRevokedProfile',
    'SignDespiteRefusal',
    'ReportRevocationAtTheEffectiveTime',
    'ShowExpiredJob',
    'AcceptFutureEffectiveTime',
    'MoveEffectiveTimeLater',
}
REQUIRED_SOURCE_SCOPES['SignerRevocation'] = {
    'formal/SignerRevocation.tla',
    'formal/SignerRevocation.cfg',
    'internal/aws/catalog/signer_jobs.go',
    'internal/aws/catalog/signer_jobs_test.go',
    'internal/aws/signer_s3.go',
    'internal/aws/signer_s3_test.go',
    'internal/aws/catalog/services_security.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/signer.json',
    'test/e2e/catalog_fixtures/signer.json',
    'test/e2e/signer_signature.py',
    'tools/console/src/signer-jobs.jsx',
    'tools/console/src/signer-jobs.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}
BASE_MODELS.add('ServerlessRepoVersions')
BASE_INVARIANTS['ServerlessRepoVersions'] = {
    'TypeOK',
    'FailedWriteFrame',
    'AtomicCreate',
    'NoDuplicates',
    'BoundedVersions',
    'NoOrphans',
    'LatestIsNewest',
    'UnshareRecorded',
    'NoReshare',
}
REQUIRED_MUTANTS['ServerlessRepoVersions'] = {
    'CommitRefusedAdd',
    'AcceptDuplicateVersion',
    'ExceedVersionLimit',
    'KeepVersionsAfterDelete',
    'CreateWithoutFirstVersion',
    'CreateApplicationDespiteInvalidTemplate',
    'ReportOldestAsLatest',
    'StoreWhenDenied',
    'UnshareWithoutManagement',
    'ReshareAfterUnshare',
    'ForgetUnshare',
    'KeepOrganizationAfterUnshare',
    'UnshareWhenNotShared',
    'KeepSharingAfterDelete',
}
REQUIRED_SOURCE_SCOPES['ServerlessRepoVersions'] = {
    'internal/aws/catalog/serverlessrepo_versions.go',
    'internal/aws/catalog/serverlessrepo_versions_test.go',
    'internal/aws/catalog/services_compute3.go',
    'internal/aws/catalog/services_compute3_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/serverlessrepo.json',
    'test/e2e/catalog_fixtures/serverlessrepo.json',
    'test/e2e/serverlessrepo_versions.py',
    'internal/aws/catalog/serverlessrepo_sharing.go',
    'internal/aws/catalog/serverlessrepo_sharing_test.go',
    'internal/aws/catalog/serverlessrepo_templates.go',
    'internal/aws/serverlessrepo_handoff_test.go',
    'test/e2e/serverlessrepo_teams.py',
    'tools/console/src/serverlessrepo-versions.jsx',
    'tools/console/src/serverlessrepo-versions.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/serverlessrepo-versions.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('EventBridgeRouting')
BASE_INVARIANTS['EventBridgeRouting'] = {
    'TypeOK',
    'TargetCap',
    'NoOrphanTargets',
    'QueueHoldsDelivered',
    'RecordsCoverAttempts',
    'FailedNeverDelivered',
    'OnlyEnabledRoutes',
    'OnlyMatchingRoutes',
}
REQUIRED_MUTANTS['EventBridgeRouting'] = {
    'DeleteRuleWithTargets',
    'ExceedTargetLimit',
    'RouteDisabledRules',
    'RouteNonMatchingRules',
    'CountFailedAsDelivered',
    'MessageWithoutQueue',
    'SkipFailureRecord',
    'DeliverToMissingQueue',
}
REQUIRED_SOURCE_SCOPES['EventBridgeRouting'] = {
    'internal/aws/catalog/events_delivery.go',
    'internal/aws/catalog/events_input.go',
    'internal/aws/catalog/events_pattern.go',
    'internal/aws/catalog/services_integration.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/store.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/events.json',
    'internal/aws/catalog/events_delivery_test.go',
    'internal/aws/catalog/services_integration_test.go',
    'internal/aws/events_sqs.go',
    'internal/aws/events_sqs_test.go',
    'internal/server/event_deliveries.go',
    'internal/server/event_deliveries_test.go',
    'internal/server/server.go',
    'test/e2e/events_routing.py',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/events.json',
    'tools/console/src/event-deliveries.jsx',
    'tools/console/src/event-deliveries.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/event-deliveries.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# AWS Outposts sites, addresses and Outposts.
BASE_MODELS.add('OutpostsSiteInventory')
BASE_INVARIANTS['OutpostsSiteInventory'] = {
    'TypeOK',
    'OutpostNeedsSite',
    'FailedWriteFrame',
    'ReadMatchesStored',
    'PagesCoverOnce',
    'RegionFrame',
    'InventoryAfterAuthorization',
    'InventoryMatchesOutpost',
    'InventoryHoldsStoredAssets',
}
REQUIRED_MUTANTS['OutpostsSiteInventory'] = {
    'DeleteSiteWithOutpost',
    'CreateOutpostWithoutSite',
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'CommitInvalidInput',
    'CommitAfterStorageFailure',
    'ReportStaleCity',
    'SkipOnNextPage',
    'RepeatPage',
    'WriteBothRegions',
    'InventoryBeforeAuthorization',
    'InventoryImplicitDenyAllowed',
    'InventoryFromOtherRegion',
    'InventoryFabricatesAsset',
}
REQUIRED_SOURCE_SCOPES['OutpostsSiteInventory'] = {
    'internal/aws/catalog/outposts_sites.go',
    'internal/aws/catalog/outposts_sites_test.go',
    'internal/aws/catalog/services_compute3.go',
    'internal/aws/catalog/services_compute3_test.go',
    'internal/aws/catalog/review_test.go',
    'internal/aws/catalog/spec.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/store.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/outposts.json',
    'test/e2e/catalog_fixtures/outposts.json',
    'test/e2e/outposts_inventory.py',
    'tools/console/src/outposts-sites.jsx',
    'tools/console/src/outposts-sites.mjs',
    'tools/console/test/outposts-sites.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'internal/aws/catalog/describe.go',
    'internal/aws/catalog/query_test.go',
    'internal/aws/catalog/securityir.go',
    'tools/console/tests/outposts-list.test.mjs',
    'tools/console/tests/fixtures/catalog-descriptors.json',
    'tools/console/src/outposts-assets.jsx',
    'tools/console/src/outposts-assets.mjs',
    'tools/console/test/outposts-assets.test.mjs',
    'test/e2e/outposts_inventory_console.py',
    'internal/aws/catalog/openapi.go',
}


# Amazon MQ broker lifecycle: clock-evaluated state, refused writes, pending values and configuration use.
BASE_MODELS.add('MQBrokerLifecycle')
BASE_INVARIANTS['MQBrokerLifecycle'] = {
    'TypeOK',
    'WriteOnlyWhenRunning',
    'RefusedWriteFrame',
    'PendingAppliedAtReboot',
    'NameReuseAfterDeletion',
    'ReadMatchesClock',
    'ConfigurationInUse',
}
REQUIRED_MUTANTS['MQBrokerLifecycle'] = {
    'EscapeClockBound',
    'AcceptWriteWhileTransitioning',
    'RecordPendingOnRefusedWrite',
    'ApplyUpdateBeforeReboot',
    'DropPendingAtReboot',
    'FreeNameWhileDeleting',
    'ReadStoredPhase',
    'DeleteConfigurationInUse',
}
REQUIRED_SOURCE_SCOPES['MQBrokerLifecycle'] = {
    'internal/aws/catalog/mq.go',
    'internal/aws/catalog/mq_broker.go',
    'internal/aws/catalog/mq_config.go',
    'internal/aws/catalog/mq_user.go',
    'internal/aws/catalog/mq_test.go',
    'internal/aws/catalog/mq_faults_test.go',
    'internal/aws/catalog/mq_review_test.go',
    'formal/MQBrokerLifecycle.tla',
    'formal/MQBrokerLifecycle.cfg',
    'internal/aws/catalog/models/mq.json',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services_data_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/mq.json',
    'test/e2e/mq_broker.py',
    'tools/console/src/mq-brokers.jsx',
    'tools/console/src/mq-brokers.mjs',
    'tools/console/test/mq-brokers.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# Amazon MWAA environments: documented rules, refused writes, Region isolation and a status that only a read DAG folder advances.
BASE_MODELS.add('MWAAEnvironmentRules')
BASE_INVARIANTS['MWAAEnvironmentRules'] = {
    'TypeOK',
    'CapacityOrdered',
    'ClassSchedulers',
    'FailedWriteFrame',
    'RegionIsolation',
    'RegionLimit',
    'StatusStaysCreating',
    'StatusFollowsFolder',
    'RoleWasPassed',
    'DeleteRemoves',
    'VersionFamilyStable',
}
REQUIRED_MUTANTS['MWAAEnvironmentRules'] = {
    'IgnoreCapacityOrder',
    'AcceptTwoSchedulersOnMicro',
    'CommitDeniedWrite',
    'CommitAfterStorageFailure',
    'ReplaceExistingName',
    'WriteOtherRegion',
    'ExceedRegionLimit',
    'AdvanceStatusWithTime',
    'DeleteKeepsRow',
    'AllowMajorVersionChange',
    'AcceptRefusedFolder',
    'UseUnpassedRole',
}
REQUIRED_SOURCE_SCOPES['MWAAEnvironmentRules'] = {
    'internal/aws/mwaa_airflow.py',
    'internal/aws/mwaa_run.go',
    'internal/aws/catalog/mwaa.go',
    'internal/aws/catalog/mwaa_dags.go',
    'internal/aws/catalog/mwaa_guest.go',
    'internal/aws/catalog/mwaa_rest.go',
    'internal/aws/catalog/mwaa_runs.go',
    'internal/aws/catalog/mwaa_schedule.go',
    'internal/aws/catalog/services_integration.go',
    'internal/aws/catalog/semantics.go',
}


# App Runner services: derived status, documented transitions, delete finality, configuration use and Region isolation.
BASE_MODELS.add('AppRunnerServiceLifecycle')
BASE_INVARIANTS['AppRunnerServiceLifecycle'] = {
    'TypeOK',
    'RefusedFrame',
    'DeleteIsFinal',
    'DocumentedTransitions',
    'WindowRespected',
    'ConfigInUseProtected',
    'PeerFrame',
}
REQUIRED_MUTANTS['AppRunnerServiceLifecycle'] = {
    'AcceptUnknownOperation',
    'CommitRefusedOperation',
    'DeleteTwice',
    'ResumeRunningService',
    'InstantOperation',
    'DeleteConfigInUse',
    'TouchPeerRegion',
}
REQUIRED_SOURCE_SCOPES['AppRunnerServiceLifecycle'] = {
    'internal/aws/catalog/apprunner_runs.go',
    'internal/aws/catalog/apprunner_runs_test.go',
    'internal/aws/catalog/apprunner_service.go',
    'internal/aws/catalog/apprunner_service_test.go',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/spec.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/apprunner.json',
    'test/e2e/catalog_fixtures/apprunner.json',
    'test/e2e/apprunner_service.py',
    'formal/AppRunnerServiceLifecycle.tla',
    'formal/AppRunnerServiceLifecycle.cfg',
}

BASE_MODELS.add('SageMakerStudio')
BASE_INVARIANTS['SageMakerStudio'] = {
    'TypeOK',
    'UniqueName',
    'UniqueId',
    'NothingProvisioned',
    'FailedWriteFrame',
    'DeleteIsScoped',
    'RegionIsolation',
    'DeniedListDisclosesNothing',
}
REQUIRED_MUTANTS['SageMakerStudio'] = {
    'IgnoreExplicitDeny',
    'CreateDuplicateName',
    'AcceptProvisioning',
    'ReuseProjectId',
    'DeleteAcrossRegions',
    'ListAcrossRegions',
    'ListWhenDenied',
    'DeleteByIdOrName',
}
REQUIRED_SOURCE_SCOPES['SageMakerStudio'] = {
    'internal/aws/catalog/services_ml.go',
    'internal/aws/catalog/sagemaker_studio_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/sagemaker.json',
    'formal/SageMakerStudio.tla',
    'formal/SageMakerStudio.cfg',
    'test/e2e/catalog_fixtures/sagemaker.json',
    'test/e2e/sagemaker_studio.py',
}

BASE_MODELS.add('CloudSearchIndex')
BASE_INVARIANTS['CloudSearchIndex'] = {
    'TypeOK',
    'DeployOnlyByIndex',
    'RefusedUploadChangesNothing',
    'AdmittedUpload',
    'SearchSeesDeployedOnly',
    'StaleEndpointRefused',
    'RecreatedDomainEmpty',
}
REQUIRED_MUTANTS['CloudSearchIndex'] = {
    'DeployOnDefine',
    'StorePartialBatch',
    'DeleteWhenRefused',
    'AcceptStaleGeneration',
    'AcceptUndeployedField',
    'IgnoreDeniedUpload',
    'SearchPendingFields',
    'SearchStaleEndpoint',
    'SearchWithoutAuthorization',
    'KeepDocumentsOnRecreate',
}
REQUIRED_SOURCE_SCOPES['CloudSearchIndex'] = {
    'internal/aws/catalog/cloudsearch.go',
    'internal/aws/catalog/cloudsearch_domain.go',
    'internal/aws/catalog/cloudsearch_test.go',
    'internal/aws/catalog/services_analytics2.go',
    'internal/aws/catalog/services_analytics2_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/cloudsearch.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'test/e2e/catalog_fixtures/cloudsearch.json',
    'test/e2e/cloudsearch_documents.py',
    'test/e2e/cloudsearch_teams.py',
    'tools/console/src/cloudsearch-domain.jsx',
    'tools/console/src/cloudsearch-domain.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('EntityResolutionMatching')
BASE_INVARIANTS['EntityResolutionMatching'] = {
    'TypeOK',
    'RefusalFrame',
    'ResubmitFrame',
    'SameKeySameGroup',
    'IsolatedStaysAlone',
    'GroupIsEarliest',
    'RecordCap',
    'NoDanglingSchema',
    'DeleteClears',
    'PeerFrame',
}
REQUIRED_MUTANTS['EntityResolutionMatching'] = {
    'DeleteSchemaInUse',
    'DeleteSkipsRegroup',
    'FailedJobKeepsAttributes',
    'IgnoreRecordCap',
    'IgnoreSharedPhone',
    'JobIgnoresRecordCap',
    'JobSkipsRegroup',
    'JoinWithoutSharedKey',
    'KeepRecordsAfterWorkflowDelete',
    'LatestFounderWins',
    'LeaveGroupsUnmerged',
    'RefusedDeleteRemovesRecord',
    'ResubmitOverwritesAttributes',
    'SplitReusesTakenID',
    'StoreRefusedRecord',
    'WriteToPeerRegion',
}
REQUIRED_SOURCE_SCOPES['EntityResolutionMatching'] = {
    'internal/aws/catalog/entityresolution.go',
    'internal/aws/catalog/entityresolution_test.go',
    'internal/aws/catalog/services_analytics.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/entityresolution.json',
    'tools/console/src/entity-resolution.jsx',
    'tools/console/src/entity-resolution.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'test/e2e/catalog_fixtures/entityresolution.json',
    'internal/aws/catalog/entityresolution_jobs.go',
    'internal/aws/catalog/entityresolution_jobs_test.go',
    'internal/aws/entityresolution_s3.go',
    'internal/aws/entityresolution_s3_test.go',
    'internal/server/server.go',
    'test/e2e/entityresolution_match.py',
    'tools/console/test/entity-resolution.test.mjs',
}
BASE_MODELS.add('AppFabricResources')
BASE_INVARIANTS['AppFabricResources'] = {
    'TypeOK',
    'ParentsExist',
    'DestinationsHaveIngestion',
    'NoDanglingAuthorizationDelete',
    'AuthorizationNeverConnected',
    'IngestionStaysDisabled',
    'EnabledOnlyWithAuthorization',
    'DestinationQuota',
    'CredentialsNotStored',
}
REQUIRED_MUTANTS['AppFabricResources'] = {
    'DeleteBundleWithChildren',
    'DeleteIngestionWithDestinations',
    'DeleteAuthorizationWithIngestion',
    'MoveTenantAwayFromIngestion',
    'ConnectWithoutApplication',
    'EnableOnCreate',
    'ExceedDestinationQuota',
    'StoreCredential',
    'UnderflowDestinationCount',
}
REQUIRED_SOURCE_SCOPES['AppFabricResources'] = {
    'internal/aws/catalog/appfabric.go',
    'internal/aws/catalog/appfabric_ingestion.go',
    'internal/aws/catalog/appfabric_ingestion_test.go',
    'internal/aws/catalog/appfabric_test.go',
    'internal/aws/catalog/services_integration.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/spec.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/appfabric.json',
    'test/e2e/catalog_fixtures/appfabric.json',
    'test/e2e/appfabric_destinations.py',
    'tools/console/src/appfabric-destinations.jsx',
    'tools/console/src/appfabric-destinations.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/appfabric-destinations.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('B2BITransformerJob')
BASE_INVARIANTS['B2BITransformerJob'] = {
    'TypeOK',
    'AcceptedOnlyIfPermitted',
    'RefusedStartFrame',
    'FailedJobNoOutput',
    'OutputFromInput',
    'ReadScope',
    'Retention',
}
REQUIRED_MUTANTS['B2BITransformerJob'] = {
    'RunWithoutOutputBucket',
    'IgnoreDenial',
    'RunIneligibleTransformer',
    'RunWithoutInput',
    'WriteOutputBeforeStoreFailure',
    'KeepJobAfterStoreFailure',
    'WriteOutputOfFailedJob',
    'FixedOutput',
    'StoreOtherInput',
    'IgnoreRegion',
    'IgnoreTransformer',
    'NeverExpire',
    'ExpireOneTickLate',
}
REQUIRED_SOURCE_SCOPES['B2BITransformerJob'] = {
    'internal/aws/catalog/b2bi_jobs.go',
    'internal/aws/catalog/b2bi_x12.go',
    'internal/aws/catalog/b2bi_jobs_test.go',
    'internal/aws/b2bi_objects.go',
    'internal/aws/b2bi_objects_test.go',
    'internal/aws/catalog/services_business.go',
    'internal/aws/catalog/services_business_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/b2bi.json',
    'internal/server/server.go',
    'test/e2e/b2bi_transform.py',
    'test/e2e/catalog_fixtures/b2bi.json',
    'tools/console/src/b2bi-jobs.jsx',
    'tools/console/src/b2bi-jobs.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/B2BITransformerJob.tla',
    'formal/B2BITransformerJob.cfg',
}

BASE_MODELS.add('SavingsPlanPurchase')
BASE_INVARIANTS['SavingsPlanPurchase'] = {
    'TypeOK',
    'OnlyCatalogOfferings',
    'TokenOnce',
    'DeletedBeforeStart',
    'ReturnWindow',
    'ReturnLimit',
    'StoredStateOnlyByRequests',
}
REQUIRED_MUTANTS['SavingsPlanPurchase'] = {
    'AcceptUnknownOffering',
    'IgnoreClientToken',
    'DeleteStartedPurchase',
    'ReturnOutsideWindow',
    'ReturnQueuedPurchase',
    'ExceedReturnLimit',
    'PromoteQueuedOnTick',
}
REQUIRED_SOURCE_SCOPES['SavingsPlanPurchase'] = {
    'internal/aws/catalog/savingsplans.go',
    'internal/aws/catalog/savingsplans_catalog.go',
    'internal/aws/catalog/savingsplans_test.go',
    'internal/aws/catalog/savingsplans_utilization.go',
    'internal/aws/catalog/savingsplans_utilization_test.go',
    'internal/aws/catalog/models/savingsplans.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/protocol.go',
    'cmd/simulator/main.go',
    'cmd/simulator/savingsplans_flag_test.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'test/e2e/catalog_fixtures/savingsplans.json',
    'test/e2e/savings_plans.py',
    'test/e2e/savings_plans_workflow.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/savings-plans.jsx',
    'tools/console/src/savings-plans.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/test/savings-plans.test.mjs',
}


# Managed Service for Prometheus: refused writes, sample age and out-of-order window, definition exclusivity and workspace cascade.
BASE_MODELS.add('ManagedPrometheusWorkspace')
BASE_INVARIANTS['ManagedPrometheusWorkspace'] = {
    'TypeOK',
    'RefusedChangesNothing',
    'AuthorizedChanges',
    'NoOrphans',
    'SampleWindow',
    'DefinitionExclusive',
}
REQUIRED_MUTANTS['ManagedPrometheusWorkspace'] = {
    'DropWriteAuthorization',
    'IgnoreOutOfOrderWindow',
    'AcceptOldSamples',
    'StoreRefusedWrite',
    'WriteAfterWorkspaceDeletion',
    'KeepSamplesOnDelete',
    'KeepDefinitionOnDelete',
    'CreateOverExistingDefinition',
    'PutWithoutDefinition',
    'UnknownDefinitionState',
}
REQUIRED_SOURCE_SCOPES['ManagedPrometheusWorkspace'] = {
    'internal/aws/catalog/amp.go',
    'internal/aws/catalog/amp_data.go',
    'internal/aws/catalog/amp_promql.go',
    'internal/aws/catalog/amp_rules.go',
    'internal/aws/catalog/amp_write.go',
    'internal/aws/catalog/amp_test.go',
    'internal/aws/catalog/amp_promql_test.go',
    'internal/aws/catalog/amp_rules_test.go',
    'internal/aws/catalog/models/amp.json',
    'test/e2e/catalog_fixtures/amp.json',
    'test/e2e/amp_workspace.py',
    'tools/console/src/amp-workspace.jsx',
    'tools/console/src/amp-workspace.mjs',
    'tools/console/test/amp-workspace.test.mjs',
}


BASE_MODELS.add('ManagedFlinkApplications')
BASE_INVARIANTS['ManagedFlinkApplications'] = {
    'TypeOK',
    'FailedWriteFrame',
    'PeerFrame',
    'StaleNeverCommits',
    'CreateStartsAtOne',
    'UpdateAdvancesByOne',
    'DeleteNeedsMatchingStamp',
    'DeleteRemovesVersions',
    'VersionsContiguous',
    'UpgradeKeepsFamily',
    'CurrentVersionRuntime',
    'EarlierVersionsKeepRuntime',
}
REQUIRED_MUTANTS['ManagedFlinkApplications'] = {
    'AcceptStaleVersion',
    'UpdateEveryRegion',
    'KeepVersionsOnDelete',
    'SkipVersionNumber',
    'CommitRefusedRequest',
    'RecreateExistingApplication',
    'CreateStartsAtTwo',
    'DeleteWithoutMatchingStamp',
    'UpgradeAcrossFamilies',
    'RewriteEarlierVersionRuntimes',
    'UpgradeKeepsOldRuntime',
}
REQUIRED_SOURCE_SCOPES['ManagedFlinkApplications'] = {
    'formal/ManagedFlinkApplications.tla',
    'formal/ManagedFlinkApplications.cfg',
    'internal/aws/catalog/flink.go',
    'internal/aws/catalog/flink_test.go',
    'internal/aws/catalog/flink_operations.go',
    'internal/aws/catalog/flink_operations_test.go',
    'internal/aws/flink_access.go',
    'internal/aws/catalog/models/kinesisanalyticsv2.json',
    'internal/aws/catalog/services_analytics2.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/kinesisanalyticsv2.json',
}

BASE_MODELS.add('BeanstalkEnvironmentDeployments')
BASE_INVARIANTS['BeanstalkEnvironmentDeployments'] = {
    'TypeOK',
    'NeverHealthy',
    'FailedUpdateKeepsVersion',
    'RefusedFrame',
    'OnlyReadyChanges',
    'OnlyLegitimateChanges',
    'FailureNotEarly',
    'TerminatedUnlisted',
    'FailureAtWindowEnd',
    'RegionIsolation',
    'StatusChangesAtWindowEnd',
    'OnlyStartAndOutcomeEvents',
}
REQUIRED_MUTANTS['BeanstalkEnvironmentDeployments'] = {
    'ReportHealthyEnvironment',
    'DeployFailedVersion',
    'UpdateBusyEnvironment',
    'TerminateBusyEnvironment',
    'TerminateWithoutPermission',
    'CreateInvalidEnvironment',
    'RefusedCreateStillLaunches',
    'RefusedUpdateRecordsEvent',
    'ShowFailureEarly',
    'ListTerminatedByDefault',
    'TouchPeerRegion',
    'CreateFailsWithoutWaiting',
    'UpdateFailsWithoutWaiting',
    'CreateStartsAtOrigin',
    'FinishBeforeWindowEnds',
    'FinishAfterWindowEnds',
    'CreateReportsEarlyFailure',
    'UpdateReportsEarlyFailure',
}
REQUIRED_SOURCE_SCOPES['BeanstalkEnvironmentDeployments'] = {
    'internal/aws/catalog/beanstalk_environments.go',
    'internal/aws/catalog/beanstalk_environments_test.go',
    'internal/aws/catalog/services_compute2.go',
    'internal/aws/catalog/services_compute2_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/elasticbeanstalk.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'test/e2e/catalog_fixtures/elasticbeanstalk.json',
    'test/e2e/beanstalk_environments.py',
    'tools/console/src/beanstalk-environments.jsx',
    'tools/console/src/beanstalk-environments.mjs',
    'tools/console/test/beanstalk-environments.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('ManagedBlockchainFabric')
BASE_INVARIANTS['ManagedBlockchainFabric'] = {
    'TypeOK',
    'NodeLimit',
    'NoOrphans',
    'FailedWriteFrame',
    'CascadeDelete',
    'PeerFrame',
}
REQUIRED_MUTANTS['ManagedBlockchainFabric'] = {
    'IgnoreNodeLimit',
    'CommitDeniedNode',
    'CommitInvalidNode',
    'DeleteMemberKeepsNodes',
    'DeleteMemberKeepsNetwork',
    'DeleteMemberIgnoresDenial',
    'DeleteNodeTouchesPeerRegion',
    'CreateNetworkTouchesPeerRegion',
}
REQUIRED_SOURCE_SCOPES['ManagedBlockchainFabric'] = {
    'internal/aws/catalog/managedblockchain.go',
    'internal/aws/catalog/managedblockchain_node.go',
    'internal/aws/catalog/managedblockchain_test.go',
    'internal/aws/catalog/models/managedblockchain.json',
    'internal/aws/catalog/services_integration.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/managedblockchain.json',
    'test/e2e/managedblockchain_fabric.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/managedblockchain-fabric.jsx',
    'tools/console/src/managedblockchain-fabric.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/test/managedblockchain-fabric.test.mjs',
}

BASE_MODELS.add('SimpleWorkflowExecution')
BASE_INVARIANTS['SimpleWorkflowExecution'] = {
    'TypeOK',
    'OneOpenPerWorkflowId',
    'ClosedHasNoOpenTasks',
    'HeldEventNeedsOpenDecision',
    'NoEventLostToClose',
    'ActivityTokenSingleUse',
    'TerminatedLeavesNoChild',
    'OpenParentKnowsItsChild',
}
REQUIRED_MUTANTS['SimpleWorkflowExecution'] = {
    'AllowSecondOpenRun',
    'TerminateKeepsActivityTask',
    'HoldEventWithoutDecisionTask',
    'CloseDespiteHeldEvent',
    'ReuseActivityToken',
    'ContinueAsNewKeepsTheClosedRun',
    'CloseKeepsTimer',
    'TerminateAbandonsChild',
    'ParentNotTold',
}
REQUIRED_SOURCE_SCOPES['SimpleWorkflowExecution'] = {
    'internal/aws/catalog/swf.go',
    'internal/aws/catalog/swf_decide.go',
    'internal/aws/catalog/swf_exec.go',
    'internal/aws/catalog/swf_links.go',
    'internal/aws/catalog/swf_state.go',
    'internal/aws/catalog/swf_tasks.go',
    'internal/aws/catalog/swf_types.go',
    'internal/aws/catalog/swf_test.go',
    'internal/aws/catalog/swf_links_test.go',
    'internal/aws/catalog/swf_settle_test.go',
    'internal/aws/catalog/models/swf.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'test/e2e/catalog_fixtures/swf.json',
    'test/e2e/swf_workflow.py',
}

BASE_MODELS.add('LightsailRecords')
BASE_INVARIANTS['LightsailRecords'] = {
    'TypeOK',
    'RefusedFrame',
    'NameExclusive',
    'DiskLimitHolds',
    'StaticLimitHolds',
    'AddressUnique',
    'RegionFrame',
    'KindFrame',
}
REQUIRED_MUTANTS['LightsailRecords'] = {
    'AllowNameReuseAcrossKinds',
    'DropStaticLimit',
    'DropDiskLimit',
    'ReuseAddress',
    'CommitRefusedCreate',
    'DeleteAcrossRegions',
    'ReleaseDeletesDisk',
}
REQUIRED_SOURCE_SCOPES['LightsailRecords'] = {
    'formal/LightsailRecords.tla',
    'formal/LightsailRecords.cfg',
    'internal/aws/catalog/lightsail.go',
    'internal/aws/catalog/lightsail_instances.go',
    'internal/aws/catalog/lightsail_instances_test.go',
    'internal/aws/catalog/lightsail_test.go',
    'internal/aws/catalog/services_lightsail.go',
    'internal/aws/catalog/models/lightsail.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'test/e2e/catalog_fixtures/lightsail.json',
    'tools/console/src/lightsail-records.jsx',
    'tools/console/src/lightsail-records.mjs',
    'tools/console/test/lightsail-records.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('GlueVisualJobRun')
BASE_INVARIANTS['GlueVisualJobRun'] = {
    'TypeOK',
    'DeniedStartFrame',
    'DeniedNoLookup',
    'RefusedStartFrame',
    'SuccessWritesOneObject',
    'FailedRunWritesNothing',
    'RunsFollowJob',
    'HistoryCap',
    'CreateNeedsPassRole',
}
REQUIRED_MUTANTS['GlueVisualJobRun'] = {
    'ReadSourceBeforeAuthorization',
    'LookupBeforeAuthorization',
    'StoreRefusedDefinition',
    'WriteOutputOnFailure',
    'SkipOutputOnSuccess',
    'KeepRunsOnJobDelete',
    'IgnoreRunCap',
    'CreateWithoutPassRole',
}
REQUIRED_SOURCE_SCOPES['GlueVisualJobRun'] = {
    'internal/aws/catalog/glue_jobrun.go',
    'internal/aws/catalog/glue_jobrun_test.go',
    'internal/aws/catalog/glue_jobrun_boundaries_test.go',
    'internal/aws/catalog/services_analytics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/glue.json',
    'internal/aws/glue_s3.go',
    'internal/aws/glue_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/glue.json',
    'test/e2e/glue_job_run.py',
    'test/e2e/glue_teams.py',
    'formal/GlueVisualJobRun.tla',
    'formal/GlueVisualJobRun.cfg',
}

# Amazon EMR clusters and S3DistCp steps: ordering, single execution, cancel, termination and rollback.
BASE_MODELS.add('EmrClusterSteps')
BASE_INVARIANTS['EmrClusterSteps'] = {
    'TypeOK',
    'StepRunsOnce',
    'FifoOrder',
    'NoRunAfterCancel',
    'RegionIsolation',
    'FailedStepWritesNothing',
    'KeptAliveNeverAutoTerminates',
    'TerminatedIsFinal',
}
REQUIRED_MUTANTS['EmrClusterSteps'] = {
    'RerunCompletedStep',
    'RunOutOfOrder',
    'RunCancelledStep',
    'ActOnAnotherRegionCluster',
    'KeepFailedStepWrites',
    'AutoTerminateKeptCluster',
    'RunInTerminatedCluster',
}
REQUIRED_SOURCE_SCOPES['EmrClusterSteps'] = {
    'internal/aws/catalog/emr_cluster.go',
    'internal/aws/catalog/emr_validate.go',
    'internal/aws/catalog/emr_cluster_test.go',
    'internal/aws/catalog/emr_faults_test.go',
    'internal/aws/emr_bridge.go',
    'internal/aws/emr_bridge_test.go',
    'internal/aws/catalog/services_analytics2.go',
    'internal/aws/catalog/services_analytics2_test.go',
    'test/e2e/emr_cluster_steps.py',
    'test/e2e/catalog_fixtures/emr.json',
}


# AWS Data Pipeline CSV copy run: activation, due-time execution and cancellation.
BASE_MODELS.add('DataPipelineCopyRun')
BASE_INVARIANTS['DataPipelineCopyRun'] = {
    'TypeOK',
    'InvalidNeverActivates',
    'NoEarlyCopy',
    'UnsuccessfulLeavesOutput',
    'CanceledNeverCopies',
    'FinishedCopiesOnce',
    'RoleGate',
    'ExecutedOnlyWhenDue',
    'PassRoleRequired',
}
REQUIRED_MUTANTS['DataPipelineCopyRun'] = {
    'ActivateInvalidDefinition',
    'CopyAtActivation',
    'ExecuteBeforeStartTime',
    'ExecuteCanceledRun',
    'CancelStillCopies',
    'FailedRunWritesOutput',
    'WriteTwice',
    'IgnoreRolePermission',
    'ActivateWithoutPassRole',
}
REQUIRED_SOURCE_SCOPES['DataPipelineCopyRun'] = {
    'internal/aws/catalog/datapipeline.go',
    'internal/aws/catalog/datapipeline_definition.go',
    'internal/aws/catalog/datapipeline_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/datapipeline.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services.go',
    'internal/aws/datapipeline_bridge.go',
    'internal/aws/datapipeline_bridge_test.go',
    'internal/aws/datapipeline_run_test.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/datapipeline.json',
    'test/e2e/datapipeline_copy.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/datapipeline.jsx',
    'tools/console/src/datapipeline.mjs',
    'tools/console/test/datapipeline.test.mjs',
}


# AWS Config: recording passes, REQUIRED_TAGS evaluation, refusals and the history bound.
BASE_MODELS.add('ConfigRecording')
BASE_INVARIANTS['ConfigRecording'] = {
    'TypeOK',
    'StoppedRecorderWritesNothing',
    'RefusedRequestChangesNothing',
    'PassRecordsCurrentState',
    'EvaluationFollowsRecordedState',
    'HistoryIsOrdered',
    'HistoryIsBounded',
}
REQUIRED_MUTANTS['ConfigRecording'] = {
    'RecordWhileStopped',
    'IgnoreDeny',
    'CommitAfterStorageFailure',
    'IgnoreTagChange',
    'TreatReplacementAsSameResource',
    'MissDeletion',
    'EvaluateUnrecordedState',
    'KeepResultOfDeletedRule',
    'KeepResultOfDeletedResource',
    'RecordUpdateAfterDeletion',
    'NoHistoryBound',
    'EvictCurrentItem',
}
REQUIRED_SOURCE_SCOPES['ConfigRecording'] = {
    'internal/aws/catalog/config_recorder.go',
    'internal/aws/catalog/config_recording.go',
    'internal/aws/catalog/config_rules.go',
    'internal/aws/catalog/config_recorder_test.go',
    'internal/aws/catalog/config_rules_test.go',
    'internal/aws/catalog/services_management.go',
    'internal/aws/catalog/services_management_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/config.json',
    'test/e2e/catalog_fixtures/config.json',
    'test/e2e/config_recording.py',
    'tools/console/src/config-recording.jsx',
    'tools/console/src/config-recording.mjs',
    'tools/console/test/config-recording.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/ConfigRecording.tla',
    'formal/ConfigRecording.cfg',
}

BASE_MODELS.add('ResourceShareInvitations')
BASE_INVARIANTS['ResourceShareInvitations'] = {
    'TypeOK',
    'InvitationMatchesAssociation',
    'ForeignInvitationUnanswered',
    'AnswerOnce',
    'PendingQuota',
    'RefusedFrame',
}
REQUIRED_MUTANTS['ResourceShareInvitations'] = {
    'KeepInvitationOnDisassociate',
    'SkipInvitationOnAssociate',
    'KeepInvitationOnShareDelete',
    'AnswerAnotherAccountsInvitation',
    'AnswerTwice',
    'IgnorePendingQuota',
    'CommitRefusedAssociation',
}
REQUIRED_SOURCE_SCOPES['ResourceShareInvitations'] = {
    'internal/aws/catalog/ram.go',
    'internal/aws/catalog/ram_test.go',
    'internal/aws/catalog/services_security.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/ram.json',
    'test/e2e/catalog_fixtures/ram.json',
    'test/e2e/ram_invitations.py',
    'tools/console/src/ram-sharing.jsx',
    'tools/console/src/ram-sharing.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/ram-sharing.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

# AWS Global Accelerator listeners and endpoint groups: parents, ports, quotas and refusal frames.
BASE_MODELS.add('GlobalAcceleratorListeners')
BASE_INVARIANTS['GlobalAcceleratorListeners'] = {
    'TypeOK',
    'ListenerParent',
    'GroupParent',
    'OneGroupPerRegion',
    'UniquePorts',
    'EndpointQuota',
    'OverridesOutsideListeners',
    'FailedWriteFrame',
}
REQUIRED_MUTANTS['GlobalAcceleratorListeners'] = {
    'UnknownOutcome',
    'ListenerOnCustomAccelerator',
    'DeleteAcceleratorWithListeners',
    'DeleteListenerWithGroups',
    'SecondGroupInRegion',
    'OverlappingListenerPorts',
    'UpdateIntoOverlap',
    'EndpointOverQuota',
    'OverrideIntoListenerPort',
    'ListenerCoversOverride',
    'UpdateCoversOverride',
    'WriteWithoutPermission',
}
REQUIRED_SOURCE_SCOPES['GlobalAcceleratorListeners'] = {
    'internal/aws/catalog/globalaccelerator.go',
    'internal/aws/catalog/globalaccelerator_route.go',
    'internal/aws/catalog/globalaccelerator_test.go',
    'internal/aws/catalog/local_question.go',
    'internal/aws/catalog/services_network.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/shield_test.go',
    'internal/aws/catalog/services_network_test.go',
    'test/e2e/aws_catalog.py',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/globalaccelerator.json',
    'test/e2e/catalog_fixtures/globalaccelerator.json',
    'test/e2e/global_accelerator_listeners.py',
    'tools/console/src/global-accelerator.jsx',
    'tools/console/src/global-accelerator.mjs',
    'tools/console/test/global-accelerator.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

# AWS Elemental MediaTailor ad insertion sessions: current sessions only, quota, fresh sequence numbers and refusal frames.
BASE_MODELS.add('MediaTailorSessions')
BASE_INVARIANTS['MediaTailorSessions'] = {
    'TypeOK',
    'ServedOnlyCurrent',
    'WithinQuota',
    'FreshSequence',
    'RefusedFrame',
    'ClockFrame',
}
REQUIRED_MUTANTS['MediaTailorSessions'] = {
    'UnknownOutcome',
    'PlayAfterExpiry',
    'PlayForeignSession',
    'SequenceNotAdvanced',
    'QuotaIgnored',
    'WriteWithoutPermission',
    'TickEndsSessions',
}
REQUIRED_SOURCE_SCOPES['MediaTailorSessions'] = {
    'internal/aws/catalog/mediatailor_playback.go',
    'internal/aws/catalog/mediatailor_session.go',
    'internal/aws/catalog/mediatailor_test.go',
    'internal/aws/catalog/services_media.go',
    'internal/aws/catalog/services_media_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/openapi.go',
    'internal/server/server.go',
    'internal/server/mediatailor_composition_test.go',
    'test/e2e/catalog_fixtures/mediatailor.json',
    'test/e2e/mediatailor_playback.py',
    'tools/console/src/mediatailor-playback.jsx',
    'tools/console/src/mediatailor-playback.mjs',
    'tools/console/test/mediatailor-playback.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

# AWS Cloud WAN policy versions and VPC attachments: numbering, LIVE execution, edges in use and refusal frames.
BASE_MODELS.add('CloudWANPolicyAttachments')
BASE_INVARIANTS['CloudWANPolicyAttachments'] = {
    'TypeOK',
    'Numbering',
    'DeletedStaysDeleted',
    'LiveExecuted',
    'ReadyNewerThanLive',
    'EdgesInUse',
    'AttachmentTransitions',
    'FailedWriteFrame',
}
REQUIRED_MUTANTS['CloudWANPolicyAttachments'] = {
    'UnknownOutcome',
    'VersionOverQuota',
    'ReuseVersionNumber',
    'ExecuteAnyVersion',
    'KeepOlderReady',
    'DeleteLiveVersion',
    'ExecuteDropsUsedEdge',
    'AttachWithoutEdge',
    'AcceptAnyAttachment',
    'WriteWithoutPermission',
}
REQUIRED_SOURCE_SCOPES['CloudWANPolicyAttachments'] = {
    'internal/aws/catalog/cloudwan.go',
    'internal/aws/catalog/cloudwan_policy.go',
    'internal/aws/catalog/cloudwan_test.go',
    'internal/aws/catalog/services_network.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/networkmanager.json',
    'test/e2e/catalog_fixtures/networkmanager.json',
    'test/e2e/cloudwan_core_network.py',
    'tools/console/src/cloud-wan.jsx',
    'tools/console/src/cloud-wan.mjs',
    'tools/console/test/cloud-wan.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('GuardDutyFindings')
BASE_INVARIANTS['GuardDutyFindings'] = {
    'TypeOK',
    'RefusedFrame',
    'RegionFrame',
    'SuppressionAtBirth',
    'LiveBudget',
    'ExpiredUntouched',
    'DetectorCascade',
    'NoSelfMember',
    'MemberQuota',
}
REQUIRED_MUTANTS['GuardDutyFindings'] = {
    'SampleIgnoringDeny',
    'ArchivePartialBatch',
    'SampleReachesPeerRegion',
    'SampleIgnoresSuppression',
    'RuleArchivesExistingFindings',
    'SampleBeyondBudget',
    'ArchiveExpiredFinding',
    'DeleteKeepsFindings',
    'AdmitSelfMember',
    'MemberBeyondQuota',
}
REQUIRED_SOURCE_SCOPES['GuardDutyFindings'] = {
    'internal/aws/catalog/guardduty_findings.go',
    'internal/aws/catalog/guardduty_members.go',
    'internal/aws/catalog/guardduty_findings_test.go',
    'internal/aws/catalog/guardduty_members_test.go',
    'internal/aws/catalog/guardduty_rules.go',
    'internal/aws/catalog/guardduty_rules_test.go',
    'internal/aws/catalog/services_security2.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/guardduty.json',
    'test/e2e/catalog_fixtures/guardduty.json',
    'test/e2e/guardduty_findings.py',
    'tools/console/src/guardduty-findings.jsx',
    'tools/console/src/guardduty-findings.mjs',
    'tools/console/test/guardduty-findings.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('AWSLicenseManagerAssociations')
BASE_INVARIANTS['AWSLicenseManagerAssociations'] = {
    'TypeOK',
    'FailedUpdateFrame',
    'NoOrphanAssociation',
    'SameRegion',
    'CountableInstances',
    'PerResourceQuota',
    'HardLimitAdmission',
    'DisabledServesNoInstance',
    'DurableRestart',
}
REQUIRED_MUTANTS['AWSLicenseManagerAssociations'] = {
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'CommitAfterStorageFailure',
    'CommitInvalidInput',
    'KeepRemovalOfRefusedUpdate',
    'DeleteConfigurationInUse',
    'AssociateAcrossRegions',
    'CountVcpuInstances',
    'ExceedPerResourceQuota',
    'SkipHardLimit',
    'AssociateDisabled',
    'DeactivateWithInstances',
    'ForgetAssociationsOnRestart',
    'ReportUnknownOperation',
}
REQUIRED_SOURCE_SCOPES['AWSLicenseManagerAssociations'] = {
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/licensemanager.go',
    'internal/aws/catalog/licensemanager_test.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/license-manager.json',
    'test/e2e/catalog_fixtures/license-manager.json',
    'test/e2e/license_manager_associations.py',
    'tools/console/src/license-associations.jsx',
    'tools/console/src/license-associations.mjs',
    'tools/console/test/license-associations.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# AWS User Notifications: CodeCommit changes become Regional notifications of matching event rules.
BASE_MODELS.add('UserNotificationsDelivery')
BASE_INVARIANTS['UserNotificationsDelivery'] = {
    'TypeOK',
    'FailedWriteFrame',
    'MatchOnly',
    'RegionalRead',
    'RetainedRead',
    'CompleteRead',
    'Cascade',
    'RuleQuota',
}
REQUIRED_MUTANTS['UserNotificationsDelivery'] = {
    'CommitRefusedWrite',
    'NotifyAggregatingConfiguration',
    'MatchAnySource',
    'StoreInEveryRegion',
    'ReadEveryRegion',
    'ReadExpiredNotifications',
    'HideRetainedNotifications',
    'KeepRulesOfDeletedConfiguration',
    'KeepNotificationsOfDeletedConfiguration',
    'SkipRuleQuota',
    'AdvancePastHorizon',
}
REQUIRED_SOURCE_SCOPES['UserNotificationsDelivery'] = {
    'internal/aws/catalog/notifications.go',
    'internal/aws/catalog/notifications_events.go',
    'internal/aws/catalog/notifications_test.go',
    'internal/aws/catalog/codecommit_content.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/services_ops_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/notifications.json',
    'test/e2e/catalog_fixtures/notifications.json',
    'test/e2e/notifications_codecommit.py',
    'tools/console/src/user-notifications.jsx',
    'tools/console/src/user-notifications.mjs',
    'tools/console/test/user-notifications.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# AWS Backup recovery points: snapshot copies, restore into new tables, retention on read and Region isolation.
BASE_MODELS.add('BackupRecoveryPoints')
BASE_INVARIANTS['BackupRecoveryPoints'] = {
    'TypeOK',
    'SnapshotCopy',
    'RestoreFromCopy',
    'FailedRestoreFrame',
    'DeleteKeepsTables',
    'RetentionOnRead',
    'VaultGuard',
    'DeniedFrame',
    'RefusedFrame',
    'RegionFrame',
}
REQUIRED_MUTANTS['BackupRecoveryPoints'] = {
    'RestoreFromLiveTable',
    'WriteDestinationOnFailedRestore',
    'AliasRecoveryPointToTable',
    'DeleteRestoredTableWithPoint',
    'ReadAtDeleteAt',
    'DeleteVaultWithRecoveryPoint',
    'BackUpWithoutPermission',
    'BackUpIntoDeletedVault',
    'RestoreIntoEveryRegion',
    'PurgeEveryRegion',
    'PurgeOnRefusedDeletion',
}
REQUIRED_SOURCE_SCOPES['BackupRecoveryPoints'] = {
    'internal/aws/catalog/backup_store.go',
    'internal/aws/catalog/backup_plans.go',
    'internal/aws/catalog/backup_jobs.go',
    'internal/aws/catalog/backup_points.go',
    'internal/aws/catalog/backup_test.go',
    'internal/aws/catalog/backup_boundaries_test.go',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services_data_test.go',
    'internal/aws/catalog/models/backup.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'test/e2e/catalog_fixtures/backup.json',
    'test/e2e/backup_restore.py',
    'tools/console/src/backup-recovery.jsx',
    'tools/console/src/backup-recovery.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/backup-recovery.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('LaunchWizardDeployments')
BASE_INVARIANTS['LaunchWizardDeployments'] = {
    'TypeOK',
    'ActiveQuotaPerRegion',
    'OnlyValidSpecifications',
    'OnlyAuthorizedWrites',
    'DryRunStoresNothing',
    'NeverProvisioned',
    'CleanupRemovesEvents',
    'RegionIsolation',
}
REQUIRED_MUTANTS['LaunchWizardDeployments'] = {
    'ExceedActiveQuota',
    'StoreInvalidSpecifications',
    'IgnoreDenial',
    'DryRunWrites',
    'ClaimProvisioned',
    'KeepEventsOnDelete',
    'DeleteAcrossRegions',
}
REQUIRED_SOURCE_SCOPES['LaunchWizardDeployments'] = {
    'internal/aws/catalog/launchwizard.go',
    'internal/aws/catalog/launchwizard_catalog.go',
    'internal/aws/catalog/launchwizard_test.go',
    'internal/aws/catalog/models/launch-wizard.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'cmd/simulator/main.go',
    'cmd/simulator/launchwizard_flag_test.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'test/e2e/catalog_fixtures/launch-wizard.json',
    'test/e2e/launch_wizard.py',
    'test/e2e/launch_wizard_workflow.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/launch-wizard.jsx',
    'tools/console/src/launch-wizard.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/test/launch-wizard.test.mjs',
}

BASE_MODELS.add('ControlTowerEnabledControls')
BASE_INVARIANTS['ControlTowerEnabledControls'] = {
    'TypeOK', 'OnlyCatalogControls', 'OnlyLiveUnits', 'OnePerPair', 'RegionIsolation', 'EnabledLimit', 'OperationRetention',
}
REQUIRED_MUTANTS['ControlTowerEnabledControls'] = {
    'AcceptUnknownControl', 'AcceptMissingUnit', 'EnableTwice', 'DisableAcrossRegions', 'IgnoreEnabledLimit', 'ReportExpiredOperations', 'PurgeRetainedOperations',
}
REQUIRED_SOURCE_SCOPES['ControlTowerEnabledControls'] = {
    'internal/aws/catalog/controltower.go',
    'internal/aws/catalog/controltower_baselines.go',
    'internal/aws/catalog/controltower_baselines_test.go',
    'internal/aws/catalog/controltower_catalog.go',
    'internal/aws/catalog/controltower_landingzone.go',
    'internal/aws/catalog/controltower_landingzone_test.go',
    'internal/aws/catalog/controltower_test.go',
    'internal/aws/catalog/models/controltower.json',
    'internal/aws/catalog/models/controlcatalog.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/value.go',
    'cmd/simulator/main.go',
    'cmd/simulator/controlcatalog_flag_test.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'test/e2e/catalog_fixtures/controltower.json',
    'test/e2e/catalog_fixtures/controlcatalog.json',
    'test/e2e/control_tower.py',
    'test/e2e/control_tower_workflow.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/control-tower.jsx',
    'tools/console/src/control-tower.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/src/aws-navigation-coverage.mjs',
    'tools/console/test/control-tower.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('HealthEventVisibility')
BASE_INVARIANTS['HealthEventVisibility'] = {
    'TypeOK',
    'VisibleOnlyToAffected',
    'EntitiesOfOwnAccount',
    'StatusFollowsClock',
    'RetentionBound',
    'DeniedDisclosesNothing',
}
REQUIRED_MUTANTS['HealthEventVisibility'] = {
    'ShowEveryAccountsEvents',
    'ShowOtherAccountsEntities',
    'StatusFromFirstRead',
    'NeverCloseEvents',
    'KeepClosedEventsForever',
    'DenialKeepsDisclosure',
}
REQUIRED_SOURCE_SCOPES['HealthEventVisibility'] = {
    'internal/aws/catalog/health.go',
    'internal/aws/catalog/health_catalog.go',
    'internal/aws/catalog/health_test.go',
    'internal/aws/catalog/models/health.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'cmd/simulator/main.go',
    'cmd/simulator/health_flag_test.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'test/e2e/catalog_fixtures/health.json',
    'test/e2e/health_events.py',
    'test/e2e/health_workflow.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/health-events.jsx',
    'tools/console/src/health-events.mjs',
    'tools/console/test/health-events.test.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/src/aws-navigation-coverage.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('MarketplaceChangeSets')
BASE_INVARIANTS['MarketplaceChangeSets'] = {
    'TypeOK',
    'LockExclusive',
    'OpenQuota',
    'OnlySucceededApplied',
    'CancelledBeforeDue',
    'SettledAtDue',
    'TerminalStable',
}
REQUIRED_MUTANTS['MarketplaceChangeSets'] = {
    'IgnoreEntityLock',
    'IgnoreOpenQuota',
    'ApplyFailedChangeSet',
    'ApplyCancelledChangeSet',
    'CancelAfterDue',
    'SettleBeforeDue',
    'SettleCancelledChangeSet',
}
REQUIRED_SOURCE_SCOPES['MarketplaceChangeSets'] = {
    'internal/aws/catalog/marketplace_catalog.go',
    'internal/aws/catalog/marketplace_changes.go',
    'internal/aws/catalog/marketplace_entities.go',
    'internal/aws/catalog/marketplace_catalog_test.go',
    'internal/aws/catalog/models/marketplace-catalog.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'test/e2e/catalog_fixtures/marketplace-catalog.json',
    'test/e2e/marketplace_catalog.py',
}

BASE_MODELS.add('TrustedAdvisorAuthoredState')
BASE_INVARIANTS['TrustedAdvisorAuthoredState'] = {
    'TypeOK',
    'DocumentedTransitions',
    'PriorityOnlyLifecycle',
    'StandardOnlyExclusion',
    'BatchLimit',
    'RefusalFrame',
    'StatusFromIncluded',
    'StaleStageHidden',
    'NoPruneWithoutFile',
}
REQUIRED_MUTANTS['TrustedAdvisorAuthoredState'] = {
    'WidenTransitions',
    'StandardTakesStage',
    'ExcludePriorityResource',
    'IgnoreBatchLimit',
    'PartialWriteOnRefusal',
    'StatusOverAllResources',
    'ShowStaleStage',
    'PruneWithoutFile',
}
REQUIRED_SOURCE_SCOPES['TrustedAdvisorAuthoredState'] = {
    'internal/aws/catalog/trustedadvisor.go',
    'internal/aws/catalog/trustedadvisor_data.go',
    'internal/aws/catalog/trustedadvisor_rules.go',
    'internal/aws/catalog/trustedadvisor_test.go',
    'internal/aws/trusted_advisor_facts.go',
    'internal/aws/trusted_advisor_facts_test.go',
    'internal/aws/catalog/models/trustedadvisor.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/protocol.go',
    'cmd/simulator/main.go',
    'cmd/simulator/trustedadvisor_flag_test.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'test/e2e/catalog_fixtures/trustedadvisor.json',
    'test/e2e/trusted_advisor.py',
    'test/e2e/trusted_advisor_workflow.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/trusted-advisor.jsx',
    'tools/console/src/trusted-advisor.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/src/aws-navigation-coverage.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/test/trusted-advisor.test.mjs',
    'formal/TrustedAdvisorAuthoredState.tla',
    'formal/TrustedAdvisorAuthoredState.cfg',
}


# DataSync executions: one launching execution per task, writes only from successful runs, launch delay, FIFO queue.
BASE_MODELS.add('DataSyncExecutions')
BASE_INVARIANTS['DataSyncExecutions'] = {
    'TypeOK',
    'OneLaunching',
    'WritesOnlyFromSuccess',
    'SuccessWrote',
    'RunsAfterDelay',
    'QueueBounded',
    'FifoLaunch',
    'QueueingDisabledNeverQueued',
}
REQUIRED_MUTANTS['DataSyncExecutions'] = {
    'LaunchBesideActiveExecution',
    'KeepFailedRunWrites',
    'CancelLeavesWrites',
    'DropSuccessfulWrites',
    'RunBeforeLaunchDelay',
    'UnboundedQueue',
    'PromoteNewestQueued',
    'QueueWhenQueueingDisabled',
}
REQUIRED_SOURCE_SCOPES['DataSyncExecutions'] = {
    'internal/aws/catalog/datasync.go',
    'internal/aws/catalog/datasync_task.go',
    'internal/aws/catalog/datasync_test.go',
    'internal/aws/catalog/models/datasync.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/datasync_s3.go',
    'internal/aws/datasync_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/datasync.json',
    'test/e2e/datasync_transfer.py',
    'tools/console/src/datasync-transfers.jsx',
    'tools/console/src/datasync-transfers.mjs',
    'tools/console/test/datasync-transfers.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}
BASE_MODELS.add('ComprehendMedicalJobs')
BASE_INVARIANTS['ComprehendMedicalJobs'] = {
    'TypeOK',
    'OnlyFailedJobs',
    'RefusedStartFrame',
    'AuthorizedStart',
    'OfferedRegionsOnly',
    'TokenUnique',
    'JobLimit',
    'RegionIsolation',
}
REQUIRED_MUTANTS['ComprehendMedicalJobs'] = {
    'StoreUnknownStatus',
    'ReportCompletedJob',
    'ReplaceJobOnTokenConflict',
    'SkipPassRole',
    'SkipStartAuthorization',
    'IgnoreUnofferedRegion',
    'IgnoreTokenReplay',
    'SkipJobLimit',
    'DescribeAcrossRegions',
}
REQUIRED_SOURCE_SCOPES['ComprehendMedicalJobs'] = {
    'internal/aws/catalog/comprehendmedical.go',
    'internal/aws/catalog/comprehendmedical_phi.go',
    'internal/aws/catalog/comprehendmedical_phi_job.go',
    'internal/aws/catalog/comprehendmedical_phi_test.go',
    'internal/aws/catalog/comprehendmedical_test.go',
    'internal/aws/catalog/models/comprehendmedical.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'test/e2e/catalog_fixtures/comprehendmedical.json',
    'test/e2e/comprehendmedical_jobs.py',
}


# Amazon Elastic VMware Service environments: Region quota, unique host names, refused-write framing,
# authorization before disclosure, Region isolation and no deployment past CREATING.
BASE_MODELS.add('EVSEnvironments')
BASE_INVARIANTS['EVSEnvironments'] = {
    'TypeOK',
    'RegionQuota',
    'UniqueHostNames',
    'HostOwnership',
    'RefusedFrame',
    'AuthorizedDisclosure',
    'RegionIsolation',
    'NeverDeployed',
}
REQUIRED_MUTANTS['EVSEnvironments'] = {
    'IgnoreExplicitDeny',
    'CreateTagsWithoutTagResource',
    'CommitInvalidInput',
    'CommitAfterStorageFailure',
    'DeleteWithoutPermission',
    'ExceedRegionQuota',
    'ShareHostName',
    'KeepHostNameOnDelete',
    'DiscloseBeforeAuthorization',
    'ReadAcrossRegions',
    'DeployAfterTime',
    'ListHostsAfterTime',
    'UnboundedClock',
}
REQUIRED_SOURCE_SCOPES['EVSEnvironments'] = {
    'internal/aws/catalog/evs.go',
    'internal/aws/catalog/evs_test.go',
    'internal/aws/catalog/models/evs.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'formal/EVSEnvironments.tla',
    'formal/EVSEnvironments.cfg',
    'test/e2e/catalog_fixtures/evs.json',
    'test/e2e/evs_environment.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/evs-environments.jsx',
    'tools/console/src/evs-environments.mjs',
    'tools/console/test/evs-environments.test.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/src/aws-navigation-coverage.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


BASE_MODELS.add('ChimeSDKSessions')
BASE_INVARIANTS['ChimeSDKSessions'] = {
    'TypeOK',
    'AttendeeLimit',
    'NoOrphanAttendees',
    'NoOrphanMemberships',
    'ModeratorIsLive',
    'RestrictedInvites',
    'RefusedRequestFrame',
}
REQUIRED_MUTANTS['ChimeSDKSessions'] = {
    'StoreUndocumentedAttendeeLimit',
    'CommitDeniedRequest',
    'IgnoreAttendeeLimit',
    'KeepAttendeesOfDeletedMeeting',
    'KeepMembershipsOfDeletedChannel',
    'KeepMembershipsOfDeletedUser',
    'JoinDeletedUser',
    'MembersInviteToRestricted',
    'KeepModeratorOfDeletedUser',
    'KeepModeratorOfDeletedChannel',
}
REQUIRED_SOURCE_SCOPES['ChimeSDKSessions'] = {
    'internal/aws/catalog/chime_meetings.go',
    'internal/aws/catalog/chime_messaging.go',
    'internal/aws/catalog/chime_meetings_test.go',
    'internal/aws/catalog/chime_messaging_test.go',
    'internal/aws/catalog/services_business.go',
    'internal/aws/catalog/services_business_test.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/chime-sdk-identity.json',
    'internal/aws/catalog/models/chime-sdk-meetings.json',
    'internal/aws/catalog/models/chime-sdk-messaging.json',
    'test/e2e/catalog_fixtures/chime-sdk-identity.json',
    'test/e2e/catalog_fixtures/chime-sdk-meetings.json',
    'test/e2e/catalog_fixtures/chime-sdk-messaging.json',
    'test/e2e/chime_sdk_sessions.py',
    'tools/console/src/chime-sdk.jsx',
    'tools/console/src/chime-sdk.mjs',
    'tools/console/test/chime-sdk.test.mjs',
    'formal/ChimeSDKSessions.tla',
    'formal/ChimeSDKSessions.cfg',
}
BASE_MODELS.add('SocialMessagingLink')
BASE_INVARIANTS['SocialMessagingLink'] = {
    'TypeOK',
    'TokenSingleUse',
    'NumberLinkedOncePerRegion',
    'WABAQuota',
    'PendingBound',
    'RegionBoundToken',
    'DeniedChangesNothing',
}
REQUIRED_MUTANTS['SocialMessagingLink'] = {
    'IgnorePendingLimit',
    'FinalizeDespiteDenial',
    'FinalizeInAnyRegion',
    'LinkNumberTwice',
    'IgnoreWABAQuota',
    'KeepTokenAfterUse',
    'DisassociateDespiteDenial',
}
REQUIRED_SOURCE_SCOPES['SocialMessagingLink'] = {
    'internal/server/social_sink.go',
    'internal/aws/catalog/socialmessaging_sink.go',
    'internal/aws/catalog/socialmessaging.go',
    'internal/aws/catalog/socialmessaging_test.go',
    'internal/aws/catalog/models/socialmessaging.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'test/e2e/catalog_fixtures/socialmessaging.json',
    'test/e2e/social_messaging.py',
}

BASE_MODELS.add('ComputeOptimizerEnrollment')
BASE_INVARIANTS['ComputeOptimizerEnrollment'] = {
    'TypeOK',
    'RecommendationsNeedOptIn',
    'ServedFromOwnRegionOnly',
    'RefusedChangesNothing',
    'DeniedLearnsNothing',
    'RegionsAreIsolated',
    'RepeatKeepsTimestamp',
    'NeverOptedInHasNoTimestamp',
}
REQUIRED_MUTANTS['ComputeOptimizerEnrollment'] = {
    'ServeWithoutOptIn',
    'ServeWholeFile',
    'WriteBeforeAuthorization',
    'OptInCheckBeforeAuthorization',
    'UpdateEveryRegion',
    'StampRepeatedStatus',
    'ActivateWithoutTimestamp',
}
REQUIRED_SOURCE_SCOPES['ComputeOptimizerEnrollment'] = {
    'internal/aws/catalog/computeoptimizer.go',
    'internal/aws/catalog/computeoptimizer_file.go',
    'internal/aws/catalog/computeoptimizer_test.go',
    'internal/aws/catalog/models/compute-optimizer.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/openapi.go',
    'cmd/simulator/main.go',
    'cmd/simulator/computeoptimizer_flag_test.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'test/e2e/catalog_fixtures/compute-optimizer.json',
    'test/e2e/compute_optimizer.py',
    'test/e2e/compute_optimizer_workflow.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/compute-optimizer.jsx',
    'tools/console/src/compute-optimizer.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/src/aws-navigation-coverage.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/test/compute-optimizer.test.mjs',
    'formal/ComputeOptimizerEnrollment.tla',
    'formal/ComputeOptimizerEnrollment.cfg',
}
BASE_MODELS.add('FirewallManagerShieldPolicy')
BASE_INVARIANTS['FirewallManagerShieldPolicy'] = {
    'TypeOK',
    'RefusedWriteFrame',
    'NoInheritedPolicy',
    'DisassociationClears',
    'RemediationProtects',
    'OnlyScopedRemediationProtects',
    'ComplianceOnRead',
}
REQUIRED_MUTANTS['FirewallManagerShieldPolicy'] = {
    'AssociateDespiteDeny',
    'AssociateWithoutOrganization',
    'KeepPoliciesOfDeletedOrganization',
    'DisassociateDespiteDeny',
    'DisassociateKeepsPolicies',
    'PutDespiteDeny',
    'PutWithoutAdministrator',
    'PutWithoutSubscription',
    'SkipRemediation',
    'ProtectTargetOutsideTheStore',
    'RemediateOutOfScope',
    'AuditCreatesProtections',
    'DeleteDespiteDeny',
    'ReportIgnoringLapsedSubscription',
}
REQUIRED_SOURCE_SCOPES['FirewallManagerShieldPolicy'] = {
    'internal/aws/catalog/fms_admin.go',
    'internal/aws/catalog/fms_policy.go',
    'internal/aws/catalog/fms_compliance.go',
    'internal/aws/catalog/fms_test.go',
    'internal/aws/catalog/fms_boundaries_test.go',
    'internal/aws/catalog/fms_faults_test.go',
    'internal/aws/fms_resources.go',
    'internal/aws/fms_resources_test.go',
    'internal/server/fms_participant_test.go',
    'internal/server/server.go',
    'internal/aws/catalog/services_security2.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/fms.json',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/fms.json',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/fms_shield_policy.py',
    'internal/aws/catalog/services_security2_test.go',
}


# Amazon AppFlow on-demand runs: records, replay, refusal and retention.
BASE_MODELS.add('AppFlowRuns')
BASE_INVARIANTS['AppFlowRuns'] = {
    'TypeOK',
    'RecordsBelongToLiveFlows',
    'RecordsInOwnRegion',
    'ReplayCreatesNoRun',
    'RefusedRecordsNothing',
    'HistoryBounded',
    'NewestKept',
    'WritesAreRecorded',
    'TokensPointToRecords',
}
REQUIRED_MUTANTS['AppFlowRuns'] = {
    'KeepRecordsOnDelete',
    'RecordInPeerRegion',
    'ReplayRunsAgain',
    'RecordOnRefusal',
    'SkipPruning',
    'PruneNewest',
    'CopyWithoutRecord',
    'KeepTokenOfPrunedRun',
}
REQUIRED_SOURCE_SCOPES['AppFlowRuns'] = {
    'internal/aws/catalog/appflow.go',
    'internal/aws/catalog/appflow_transfer_test.go',
    'internal/aws/catalog/services_analytics2.go',
    'internal/aws/catalog/services_analytics2_test.go',
    'internal/aws/catalog/appflow_trigger_contract_test.go',
    'internal/aws/appflow_transfer.go',
    'internal/aws/appflow_transfer_test.go',
    'test/e2e/appflow_transfer.py',
    'test/e2e/catalog_fixtures/appflow.json',
}

BASE_MODELS.add('ArtifactDocumentCatalog')
BASE_INVARIANTS['ArtifactDocumentCatalog'] = {
    'TypeOK',
    'NoRepeat',
    'NoSkip',
    'TokenBound',
    'DeniedLearnsNothing',
    'DetailNeedsAllow',
    'HeldVersionOnly',
}
REQUIRED_MUTANTS['ArtifactDocumentCatalog'] = {
    'RepeatLastRecordOfPage',
    'SkipFirstRecordOfNextPage',
    'EndListBeforeLastRecord',
    'AcceptTokenOfAnotherFile',
    'LeaveTokenPositionPastTheFile',
    'AnswerDeniedOnlyWhenHeld',
    'ReportMissingBeforeAuthorization',
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'GrantOnWildcardAllowAlone',
    'ReturnAnotherVersion',
}
REQUIRED_SOURCE_SCOPES['ArtifactDocumentCatalog'] = {
    'internal/aws/catalog/artifact_downloads.go',
    'internal/aws/catalog/artifact_downloads_test.go',
    'internal/aws/catalog/artifact_documents.go',
    'internal/aws/catalog/artifact_documents_test.go',
    'internal/aws/catalog/services_ops2.go',
    'internal/aws/catalog/services_ops2_test.go',
    'internal/aws/catalog/models/artifact.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'cmd/simulator/main.go',
    'cmd/simulator/artifact_flag_test.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'test/e2e/catalog_fixtures/artifact.json',
    'test/e2e/artifact_documents.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/artifact-documents.jsx',
    'tools/console/src/artifact-documents.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/test/artifact-documents.test.mjs',
}

BASE_MODELS.add('DetectiveMembership')
BASE_INVARIANTS['DetectiveMembership'] = {
    'TypeOK',
    'MembersNeedGraph',
    'QuotaHeld',
    'InvitedIsInLedger',
    'AdministratorIsNoMember',
    'DeniedFrame',
    'StorageFailureFrame',
    'RegionFrame',
    'RepeatedCreateFrame',
    'KeptMember',
}
REQUIRED_MUTANTS['DetectiveMembership'] = {
    'KeepMembersOfDeletedGraph',
    'DropMemberQuota',
    'InviteUnverifiedAccount',
    'InviteAdministrator',
    'CreateWithoutPermission',
    'CreateAfterStorageFailure',
    'InviteWithoutPermission',
    'InviteAfterStorageFailure',
    'RemoveWithoutPermission',
    'RemoveAfterStorageFailure',
    'DeleteWithoutPermission',
    'DeleteAfterStorageFailure',
    'DeleteThroughOtherRegion',
    'InviteThroughOtherRegion',
    'RepeatedCreateClearsMembers',
    'ReverifyStoredMember',
    'StoreUnknownStatus',
}
REQUIRED_SOURCE_SCOPES['DetectiveMembership'] = {
    'internal/aws/catalog/detective_members.go',
    'internal/aws/catalog/detective_members_test.go',
    'internal/aws/catalog/services_security.go',
    'internal/aws/catalog/services_security_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/detective.json',
    'test/e2e/catalog_fixtures/detective.json',
    'test/e2e/detective_members.py',
    'formal/DetectiveMembership.tla',
    'formal/DetectiveMembership.cfg',
}

BASE_MODELS.add('ResilienceHubAppVersions')
BASE_INVARIANTS['ResilienceHubAppVersions'] = {
    'TypeOK',
    'PublishedFromDraft',
    'PublishedBound',
    'RefusedWriteFrame',
    'DraftLeavesPublished',
    'PublishCopiesDraft',
    'NoVersionsWithoutApp',
}
REQUIRED_MUTANTS['ResilienceHubAppVersions'] = {
    'PublishWithoutDraft',
    'PublishBeyondLimit',
    'StoreDeniedDraft',
    'StoreInvalidDraft',
    'PublishWhenDenied',
    'DraftRewritesRelease',
    'PublishClearsDraft',
    'PublishReplacesRelease',
    'DeleteKeepsVersions',
    'DeleteKeepsDraft',
    'StoreDraftWithoutApp',
    'StoreUnknownTemplate',
}
REQUIRED_SOURCE_SCOPES['ResilienceHubAppVersions'] = {
    'internal/aws/catalog/resiliencehub_versions.go',
    'internal/aws/catalog/resiliencehub_versions_test.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/services_ops_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/resiliencehub.json',
    'test/e2e/catalog_fixtures/resiliencehub.json',
    'test/e2e/resiliencehub_versions.py',
    'tools/console/src/resiliencehub-versions.jsx',
    'tools/console/src/resiliencehub-versions.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/resiliencehub-versions.test.mjs',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}
BASE_MODELS.add('AutoScalingCapacity')
BASE_INVARIANTS['AutoScalingCapacity'] = {
    'TypeOK',
    'DesiredWithinLimits',
    'ReferenceHeld',
    'RefusedFrame',
    'HonoredCooldown',
    'CooldownFollowsChange',
    'SameCapacityFrame',
}
REQUIRED_MUTANTS['AutoScalingCapacity'] = {
    'AcceptCapacityOutsideLimits',
    'PolicyIgnoresLimits',
    'KeepCapacityOutsideNewLimits',
    'DeleteReferencedLaunchConfiguration',
    'CreateGroupWithoutLaunchConfiguration',
    'StartCooldownOnRefusal',
    'ManualChangeIgnoresHonoredCooldown',
    'PolicyIgnoresHonoredCooldown',
    'PolicyCooldownIgnored',
    'NoCooldownAfterChange',
    'NoCooldownAfterLimitChange',
    'CooldownOnUnchangedCapacity',
}
REQUIRED_SOURCE_SCOPES['AutoScalingCapacity'] = {
    'internal/aws/catalog/autoscaling_groups.go',
    'internal/aws/catalog/autoscaling_groups_test.go',
    'internal/aws/catalog/autoscaling_policies.go',
    'internal/aws/catalog/autoscaling_policies_test.go',
    'internal/aws/catalog/services_compute2.go',
    'internal/aws/catalog/services_compute2_test.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/autoscaling.json',
    'test/e2e/catalog_fixtures/autoscaling.json',
    'test/e2e/autoscaling_groups.py',
    'tools/console/src/autoscaling-groups.jsx',
    'tools/console/src/autoscaling-groups.mjs',
    'tools/console/test/autoscaling-groups.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}
BASE_MODELS.add('PaymentCryptographyKeys')
BASE_INVARIANTS['PaymentCryptographyKeys'] = {
    'TypeOK',
    'UseNeedsEnabledLiveKey',
    'AliasUseNeedsAssociation',
    'PendingKeyIsDisabled',
    'DeletionIsFinal',
    'MaterialErasedOnlyAfterDeletion',
}
REQUIRED_MUTANTS['PaymentCryptographyKeys'] = {
    'UseDisabledKey',
    'UseThroughUnassignedAlias',
    'DeleteLeavesKeyEnabled',
    'StartPendingKey',
    'RestoreAfterDeadline',
    'EraseScheduledKey',
    'DeadlineOutOfRange',
}
REQUIRED_SOURCE_SCOPES['PaymentCryptographyKeys'] = {
    'internal/aws/catalog/paymentcrypto_algorithms.go',
    'internal/aws/catalog/paymentcrypto_aliases.go',
    'internal/aws/catalog/paymentcrypto_data.go',
    'internal/aws/catalog/paymentcrypto_keys.go',
    'internal/aws/catalog/paymentcrypto_spec.go',
    'internal/aws/catalog/paymentcrypto_algorithms_test.go',
    'internal/aws/catalog/paymentcrypto_data_test.go',
    'internal/aws/catalog/paymentcrypto_test.go',
    'internal/aws/catalog/services_security2_test.go',
    'internal/aws/catalog/models/payment-cryptography.json',
    'internal/aws/catalog/models/payment-cryptography-data.json',
    'test/e2e/catalog_fixtures/payment-cryptography.json',
    'test/e2e/catalog_fixtures/payment-cryptography-data.json',
    'test/e2e/payment_cryptography_keys.py',
    'formal/PaymentCryptographyKeys.tla',
    'formal/PaymentCryptographyKeys.cfg',
}
BASE_MODELS.add('GrafanaWorkspacePermissions')
BASE_INVARIANTS['GrafanaWorkspacePermissions'] = {
    'TypeOK',
    'FailedWriteFrame',
    'OneRoleKept',
    'InstructionAllOrNothing',
    'EntryLimit',
    'RevokeHeldOnly',
    'UpgradeOnly',
    'DeleteClearsPermissions',
}
REQUIRED_MUTANTS['GrafanaWorkspacePermissions'] = {
    'CreateUnlistedVersion',
    'CommitDeniedAdd',
    'CommitAfterStorageFailure',
    'ReplaceHeldRole',
    'ApplyPartOfInstruction',
    'ExceedEntryLimit',
    'RevokeAnotherRole',
    'AllowDowngrade',
    'DeleteKeepsPermissions',
    'AddWithoutWorkspace',
}
REQUIRED_SOURCE_SCOPES['GrafanaWorkspacePermissions'] = {
    'internal/aws/catalog/grafana_panel.go',
    'internal/aws/catalog/grafana_panel_test.go',
    'internal/aws/catalog/grafana_workspace.go',
    'internal/aws/catalog/grafana_workspace_test.go',
    'internal/aws/catalog/services_health.go',
    'internal/aws/catalog/services_health_test.go',
    'internal/aws/catalog/models/grafana.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/grafana_role.go',
    'test/e2e/catalog_fixtures/grafana.json',
    'test/e2e/grafana_workspace.py',
}

# Amazon Bedrock AgentCore Runtime: versions, DEFAULT and pinned endpoints, workload identity and refused requests.
BASE_MODELS.add('AgentCoreRuntimeLifecycle')
BASE_INVARIANTS['AgentCoreRuntimeLifecycle'] = {
    'TypeOK',
    'DefaultFollowsLatest',
    'EndpointsOnStoredVersions',
    'IdentityWithRuntime',
    'NoOrphans',
    'VersionQuota',
    'RefusedFrame',
    'LiveIsSettledTarget',
}
REQUIRED_MUTANTS['AgentCoreRuntimeLifecycle'] = {
    'UpdateKeepsDefault',
    'PinUnstoredVersion',
    'DeleteKeepsIdentity',
    'DeleteKeepsVersions',
    'IgnoreVersionQuota',
    'ChangeWithoutAuthorization',
    'SettleWithoutServingTarget',
}
REQUIRED_SOURCE_SCOPES['AgentCoreRuntimeLifecycle'] = {
    'internal/aws/agentcore_run.go',
    'internal/aws/agentcore_adapter.py',
    'internal/aws/catalog/agentcore_runtime.go',
    'internal/aws/catalog/agentcore_sessions.go',
    'internal/aws/catalog/agentcore_sessions_test.go',
    'internal/aws/catalog/agentcore_tags.go',
    'internal/aws/catalog/agentcore_test.go',
    'internal/aws/catalog/agentcore_boundaries_test.go',
    'internal/aws/catalog/agentcore_lifecycle_test.go',
    'internal/aws/catalog/services_ml.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/bedrock-agentcore-control.json',
    'internal/aws/catalog/models/bedrock-agentcore.json',
    'test/e2e/catalog_fixtures/bedrock-agentcore-control.json',
    'test/e2e/catalog_fixtures/bedrock-agentcore.json',
    'test/e2e/agentcore_runtimes.py',
    'formal/AgentCoreRuntimeLifecycle.tla',
    'formal/AgentCoreRuntimeLifecycle.cfg',
}

BASE_MODELS.add('MacieClassificationJob')
BASE_INVARIANTS['MacieClassificationJob'] = {
    'TypeOK',
    'FindingsHaveJobs',
    'OnlyDetected',
    'RefusedWriteFrame',
    'CompleteAtCreation',
    'TokenRunsOnce',
    'RetentionOnRead',
    'PruneOnlyExpired',
}
REQUIRED_MUTANTS['MacieClassificationJob'] = {
    'CommitStaleAnalysis',
    'AdvanceClockPastItsBound',
    'StoreFindingsWithoutTheirJob',
    'AnalyzeUnclassifiableObject',
    'IgnoreOccurrencesThreshold',
    'CommitDeniedJob',
    'CommitInvalidJob',
    'CommitAfterStorageFailure',
    'RunReplayedTokenAgain',
    'SkipEligibleObject',
    'LeaveJobRunning',
    'ForgetClientToken',
    'ShowExpiredFinding',
    'DropRetainedFindings',
    'KeepExpiredFindings',
}
REQUIRED_SOURCE_SCOPES['MacieClassificationJob'] = {
    'internal/aws/catalog/macie_cost_test.go',
    'internal/aws/catalog/macie_jobs.go',
    'internal/aws/catalog/macie_findings.go',
    'internal/aws/catalog/macie_match.go',
    'internal/aws/catalog/macie_jobs_test.go',
    'internal/aws/catalog/macie_lab_test.go',
    'internal/aws/catalog/macie_match_test.go',
    'internal/aws/catalog/macie_boundaries_test.go',
    'internal/aws/catalog/macie_access_test.go',
    'internal/aws/catalog/macie_lists_test.go',
    'internal/aws/macie_s3.go',
    'internal/aws/macie_s3_test.go',
    'internal/server/macie_classification_test.go',
    'internal/server/server.go',
    'internal/aws/catalog/services_security2.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/macie2.json',
    'test/e2e/catalog_fixtures/macie2.json',
    'test/e2e/macie_classification.py',
    'formal/MacieClassificationJob.tla',
    'formal/MacieClassificationJob.cfg',
}

BASE_MODELS.add('CodePipelineExecutions')
BASE_INVARIANTS['CodePipelineExecutions'] = {
    'TypeOK',
    'StageLock',
    'OneInbound',
    'QueueOrder',
    'NoIdleStage',
    'DeployNeedsApproval',
    'FullPeriod',
    'TerminalFrame',
}
REQUIRED_MUTANTS['CodePipelineExecutions'] = {
    'UnknownStatus',
    'EnterLockedStage',
    'KeepOlderWaiting',
    'QueueNewestFirst',
    'LeaveStageIdleAfterStop',
    'DeployAfterStop',
    'DeployAfterUpdate',
    'DeployRejected',
    'KeepExpiredApproval',
    'ReuseFirstDeadline',
    'CancelFinishedExecution',
}
REQUIRED_SOURCE_SCOPES['CodePipelineExecutions'] = {
    'internal/aws/catalog/codepipeline.go',
    'internal/aws/catalog/codepipeline_exec.go',
    'internal/aws/catalog/codepipeline_run.go',
    'internal/aws/catalog/codepipeline_events.go',
    'internal/aws/catalog/codepipeline_events_test.go',
    'internal/aws/catalog/codepipeline_retry_test.go',
    'internal/aws/catalog/codepipeline_source.go',
    'internal/aws/catalog/codepipeline_source_test.go',
    'internal/aws/catalog/codebuild_clone.go',
    'internal/aws/catalog/codeconnections.go',
    'internal/aws/coderepo/coderepo.go',
    'internal/aws/coderepo/coderepo_test.go',
    'internal/aws/object_parts.go',
    'internal/aws/object_parts_test.go',
    'internal/aws/pipeline_events.go',
    'internal/aws/pipeline_events_test.go',
    'internal/aws/pipeline_notices.go',
    'internal/aws/provision_pipeline.go',
    'internal/aws/provision_pipeline_test.go',
    'internal/aws/service_grants.go',
    'internal/aws/provision/pipeline.go',
    'internal/aws/provision/build_project.go',
    'internal/aws/provision/build_project_test.go',
    'internal/aws/catalog/codepipeline_build.go',
    'internal/aws/catalog/codepipeline_build_test.go',
    'internal/aws/codepipeline_delegated.go',
    'internal/aws/codepipeline_delegated_test.go',
    'internal/aws/catalog/codepipeline_test.go',
    'internal/aws/catalog/codepipeline_flow_test.go',
    'internal/aws/catalog/codepipeline_boundaries_test.go',
    'internal/aws/codepipeline_objects.go',
    'internal/aws/codepipeline_objects_test.go',
    'internal/aws/catalog/models/codepipeline.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/catalog/services_compute_test.go',
    'internal/aws/catalog/engine.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/codepipeline.json',
    'test/e2e/codepipeline_release.py',
    'formal/CodePipelineExecutions.tla',
    'formal/CodePipelineExecutions.cfg',
}

BASE_MODELS.add('CodeDeployDeployments')
BASE_INVARIANTS['CodeDeployDeployments'] = {
    'TypeOK',
    'RefusedCallFrame',
    'OneActivePerGroup',
    'NoOrphanDeployment',
    'CompletionIsFinal',
    'StopRequestRecorded',
}
REQUIRED_MUTANTS['CodeDeployDeployments'] = {
    'CreateDeploymentIgnoresDeny',
    'StopIgnoresDeny',
    'DeleteGroupIgnoresDeny',
    'SecondActiveDeploymentInGroup',
    'DeploymentInMissingGroup',
    'DeleteGroupKeepsDeployments',
    'StopCompletedDeployment',
    'StopLosesRollbackRequest',
    'SucceededStatus',
}
REQUIRED_SOURCE_SCOPES['CodeDeployDeployments'] = {
    'internal/aws/catalog/codedeploy_groups.go',
    'internal/aws/catalog/codedeploy_deployments.go',
    'internal/aws/catalog/codedeploy_test.go',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/codedeploy.json',
    'test/e2e/catalog_fixtures/codedeploy.json',
    'test/e2e/codedeploy_deployments.py',
    'formal/CodeDeployDeployments.tla',
    'formal/CodeDeployDeployments.cfg',
}
BASE_MODELS.add('VPCLatticeRequestPath')
BASE_INVARIANTS['VPCLatticeRequestPath'] = {
    'TypeOK',
    'NoOrphanAssociation',
    'CountMatches',
    'FailedWriteFrame',
    'ResolvedRoute',
    'AuthorizedRoute',
    'InactivePolicyIgnored',
    'DenialReason',
}
REQUIRED_MUTANTS['VPCLatticeRequestPath'] = {
    'DeleteNetworkWithAssociations',
    'DeleteAssociatedService',
    'AssociateMissingService',
    'DisassociateKeepsCount',
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'RouteWithoutServiceAssociation',
    'RouteWithoutVpcAssociation',
    'SkipIdentityPolicy',
    'MissingNetworkPolicyAllows',
    'SkipServicePolicy',
    'EvaluateInactivePolicy',
    'ReportServiceForNetworkDenial',
}
REQUIRED_SOURCE_SCOPES['VPCLatticeRequestPath'] = {
    'formal/VPCLatticeRequestPath.tla',
    'formal/VPCLatticeRequestPath.cfg',
    'internal/aws/catalog/lattice.go',
    'internal/aws/catalog/lattice_auth.go',
    'internal/aws/catalog/lattice_traffic.go',
    'internal/aws/catalog/lattice_test.go',
    'internal/aws/catalog/services_network.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/vpc-lattice.json',
    'internal/server/vpc_lattice_test.go',
    'test/e2e/catalog_fixtures/vpc-lattice.json',
    'test/e2e/vpc_lattice_request.py',
    'tools/console/src/vpc-lattice.jsx',
    'tools/console/src/vpc-lattice.mjs',
    'tools/console/test/vpc-lattice.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/tests/fixtures/catalog-descriptors.json',
}

BASE_MODELS.add('AuditManagerAssessmentReport')
BASE_INVARIANTS['AuditManagerAssessmentReport'] = {
    'TypeOK',
    'RefusedRequestFrame',
    'DailyQuota',
    'InactiveIsFinal',
    'InactiveIsReadOnly',
    'ReportHoldsSelection',
    'FailedReportLeavesBucket',
}
REQUIRED_MUTANTS['AuditManagerAssessmentReport'] = {
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'CommitAfterStorageFailure',
    'ServeAnotherRegion',
    'CommitInvalidRequest',
    'DropDailyQuota',
    'ForgetTodaysUploads',
    'AllowReactivation',
    'ImportWhenInactive',
    'PublishUnselected',
    'EmptyReport',
    'WriteBeforeRefusal',
    'SelectUnstoredEvidence',
}
REQUIRED_SOURCE_SCOPES['AuditManagerAssessmentReport'] = {
    'internal/aws/catalog/auditmanager_collect.go',
    'internal/aws/catalog/auditmanager_collect_test.go',
    'internal/aws/catalog/auditmanager.go',
    'internal/aws/catalog/auditmanager_assessment.go',
    'internal/aws/catalog/auditmanager_evidence.go',
    'internal/aws/catalog/auditmanager_report.go',
    'internal/aws/catalog/auditmanager_test.go',
    'internal/aws/catalog/auditmanager_library_test.go',
    'internal/aws/catalog/auditmanager_assessment_test.go',
    'internal/aws/catalog/auditmanager_evidence_test.go',
    'internal/aws/catalog/auditmanager_report_test.go',
    'internal/aws/catalog/auditmanager_iam_test.go',
    'internal/aws/catalog/services_security2.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/auditmanager.json',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/auditmanager.json',
    'test/e2e/auditmanager_report.py',
    'tools/console/src/auditmanager.jsx',
    'tools/console/src/auditmanager.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('ElastiCacheSnapshotLifecycle')
BASE_INVARIANTS['ElastiCacheSnapshotLifecycle'] = {
    'TypeOK',
    'WriteOnlyWhenAvailable',
    'RefusedWriteFrame',
    'SnapshotNameIsNew',
    'FinalSnapshotWithDelete',
    'SnapshotOutlivesSource',
    'SnapshotDeletedWhenAvailable',
    'ReadMatchesClock',
}
REQUIRED_MUTANTS['ElastiCacheSnapshotLifecycle'] = {
    'EscapeClockBound',
    'AcceptModifyWhileBusy',
    'RecordTransitionOnRefusedModify',
    'OverwriteSnapshot',
    'KeepSourceAfterFinalSnapshot',
    'CascadeSnapshotOnDelete',
    'DeleteCreatingSnapshot',
    'ReadStoredTransition',
}
REQUIRED_SOURCE_SCOPES['ElastiCacheSnapshotLifecycle'] = {
    'internal/aws/catalog/ports.go',
    'internal/aws/catalog/redis.go',
    'internal/aws/catalog/redis_access.go',
    'internal/aws/catalog/redis_collections.go',
    'internal/aws/catalog/redis_commands.go',
    'internal/aws/catalog/redis_protocol.go',
    'internal/aws/catalog/redis_store.go',
    'internal/aws/sts_ports.go',
    'internal/server/local_ports.go',
    'internal/server/local_ports_test.go',
    'internal/server/redis_test.go',
    'internal/aws/catalog/elasticache_lifecycle.go',
    'internal/aws/catalog/elasticache_lifecycle_test.go',
    'internal/aws/catalog/services_data2.go',
    'internal/aws/catalog/services_data2_test.go',
    'internal/aws/catalog/services_records_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/models/elasticache.json',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/elasticache.json',
    'test/e2e/elasticache_snapshots.py',
    'tools/console/src/elasticache-caches.jsx',
    'tools/console/src/elasticache-caches.mjs',
    'tools/console/test/elasticache-caches.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/ElastiCacheSnapshotLifecycle.tla',
    'formal/ElastiCacheSnapshotLifecycle.cfg',
}
BASE_MODELS.add('FraudDetectorVersions')
BASE_INVARIANTS['FraudDetectorVersions'] = {
    'TypeOK',
    'OneActive',
    'HeldRulesExist',
    'VersionHasRule',
    'DocumentedStatusChange',
    'ActiveVersionKept',
    'RefusedWriteFrame',
    'EvaluatedRulesExist',
    'FirstMatchedStops',
    'AllMatchedComplete',
}
REQUIRED_MUTANTS['FraudDetectorVersions'] = {
    'KeepPreviousActiveVersion',
    'DeleteHeldRule',
    'ActivateWithoutRules',
    'CreateEmptyVersion',
    'DraftToInactive',
    'DeleteActiveVersion',
    'CommitRefusedWrite',
    'EvaluateMissingRule',
    'FirstMatchedReturnsAll',
    'AllMatchedStopsAtFirst',
}
REQUIRED_SOURCE_SCOPES['FraudDetectorVersions'] = {
    'internal/aws/catalog/fraud_detector.go',
    'internal/aws/catalog/fraud_expression.go',
    'internal/aws/catalog/fraud_detector_test.go',
    'internal/aws/catalog/fraud_expression_test.go',
    'internal/aws/catalog/services_ml2.go',
    'internal/aws/catalog/services_ml2_test.go',
    'internal/aws/catalog/models/frauddetector.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/openapi.go',
    'test/e2e/catalog_fixtures/frauddetector.json',
    'test/e2e/frauddetector_rules.py',
}

BASE_MODELS.add('CloudTrailEventHistory')
BASE_INVARIANTS['CloudTrailEventHistory'] = {
    'TypeOK',
    'ExecutedRequestRecorded',
    'SuppliedEventReadable',
    'KindsKeepApart',
    'NoFutureEvent',
    'FailedRequestFrame',
    'RecordRegionFrame',
    'BoundedHistory',
    'LookupRegion',
    'LookupWindow',
    'LoggingRefusalFrame',
    'LoggingRegionFrame',
}
REQUIRED_MUTANTS['CloudTrailEventHistory'] = {
    'SupplyFutureEvent',
    'SupplyIntoFullHistory',
    'SuppliedTakesRecordedPlace',
    'SupplyExpiredEvent',
    'SkipSuppliedEvent',
    'RecordFailedRequest',
    'SkipRefusedRequest',
    'RecordInAnotherRegion',
    'DropNewestAtBound',
    'NoHistoryBound',
    'PruneEveryRegion',
    'BoundAcrossRegions',
    'LookupEveryRegion',
    'LookupIgnoresRetention',
    'IgnoreLoggingDeny',
    'AcceptImplicitDeny',
    'StartMissingTrail',
    'WriteEveryRegion',
}
REQUIRED_SOURCE_SCOPES['CloudTrailEventHistory'] = {
    'internal/aws/catalog/cloudtrail_events.go',
    'internal/aws/catalog/cloudtrail_events_test.go',
    'internal/aws/catalog/services_management.go',
    'internal/aws/catalog/services_management_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/cloudtrail.json',
    'test/e2e/catalog_fixtures/cloudtrail.json',
    'test/e2e/cloudtrail_events.py',
    'formal/CloudTrailEventHistory.tla',
    'formal/CloudTrailEventHistory.cfg',
    'internal/server/cloudtrail_events_test.go',
    'internal/aws/catalog/cloudtrail_native.go',
    'internal/aws/catalog/cloudtrail_native_test.go',
    'internal/aws/cloudtrail_native.go',
    'internal/server/cloudtrail_native_events_test.go',
    'test/e2e/cloudtrail_native_events.py',
    'internal/aws/catalog/cloudtrail_synthetic.go',
    'internal/aws/catalog/cloudtrail_synthetic_test.go',
}


# AWS Service Catalog provisioning: reservation, local stack request, outcome, access and cleanup.
BASE_MODELS.add('ServiceCatalogProvisioning')
BASE_INVARIANTS['ServiceCatalogProvisioning'] = {
    'TypeOK',
    'RefusalFrame',
    'LaunchRequiresAccess',
    'AvailableHasStack',
    'FailedProvisionNoStack',
    'InterruptedCanTerminate',
    'TerminationRemovesStack',
    'FailedTerminationKeepsProduct',
    'PortfolioDeleteGuard',
}
REQUIRED_MUTANTS['ServiceCatalogProvisioning'] = {
    'UnknownProvisionedStatus',
    'RecordRefusedProvisioning',
    'LaunchWithoutGrant',
    'LaunchWithoutAssociation',
    'LaunchDespiteIAMDenial',
    'ReportAvailableAfterFailure',
    'CreateStackDespiteFailure',
    'ReportInterruptedAsUnderChange',
    'KeepStackOnTermination',
    'RemoveProductOnFailedDeletion',
    'DeleteUsedPortfolio',
    'AssociateDeletedPortfolio',
}
REQUIRED_SOURCE_SCOPES['ServiceCatalogProvisioning'] = {
    'internal/aws/catalog/servicecatalog.go',
    'internal/aws/catalog/servicecatalog_access.go',
    'internal/aws/catalog/servicecatalog_provision.go',
    'internal/aws/catalog/servicecatalog_test.go',
    'internal/aws/catalog/servicecatalog_boundaries_test.go',
    'internal/aws/catalog/servicecatalog_edges_test.go',
    'internal/aws/catalog/services_management.go',
    'internal/aws/catalog/models/servicecatalog.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/servicecatalog_stacks.go',
    'internal/aws/servicecatalog_stacks_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/servicecatalog.json',
    'test/e2e/servicecatalog_provision.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/service-catalog.jsx',
    'tools/console/src/service-catalog.mjs',
    'tools/console/test/service-catalog.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/ServiceCatalogProvisioning.tla',
    'formal/ServiceCatalogProvisioning.cfg',
}

BASE_MODELS.add('SecurityHubFindings')
BASE_INVARIANTS['SecurityHubFindings'] = {
    'TypeOK',
    'DeniedFrame',
    'HubGate',
    'StaleIgnored',
    'ProviderRecorded',
    'CustomerShield',
    'WorkflowKept',
    'UpdatedAtKept',
    'DisableKeepsFindings',
    'RegionFrame',
}
REQUIRED_MUTANTS['SecurityHubFindings'] = {
    'ImportDespiteDenial',
    'ImportWithoutHub',
    'UpdateDespiteDenial',
    'UpdateWithoutHub',
    'EnableDespiteDenial',
    'AcceptEqualUpdatedAt',
    'ProviderOverwritesCustomer',
    'LoseProviderValue',
    'ImportResetsWorkflow',
    'UpdateTouchesUpdatedAt',
    'UpdateStoresUnknownWorkflow',
    'DisableDeletesFindings',
    'ImportCrossesRegion',
    'PeerImportCrossesRegion',
}
REQUIRED_SOURCE_SCOPES['SecurityHubFindings'] = {
    'internal/aws/catalog/securityhub_state.go',
    'internal/aws/catalog/securityhub_findings.go',
    'internal/aws/catalog/securityhub_filters.go',
    'internal/aws/catalog/securityhub_standards.go',
    'internal/aws/catalog/securityhub_controls_data.go',
    'internal/aws/catalog/securityhub_test.go',
    'internal/aws/catalog/securityhub_findings_test.go',
    'internal/aws/catalog/services_security.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/securityhub.json',
    'test/e2e/catalog_fixtures/securityhub.json',
    'test/e2e/securityhub_findings.py',
    'formal/SecurityHubFindings.tla',
    'formal/SecurityHubFindings.cfg',
}

BASE_MODELS.add('SMSLocalSink')
BASE_INVARIANTS['SMSLocalSink'] = {
    'TypeOK',
    'RefusedWriteFrame',
    'MembersAreSenders',
    'PoolNeverEmpty',
    'NoMembersWithoutPool',
    'SinkOnlySimulatorNumbers',
    'DocumentedOutcome',
    'SenderOfDestinationCountry',
    'SinkBound',
    'FeedbackOnlyWhenRequested',
    'FeedbackFailsAtTheHour',
    'FeedbackPendingBeforeTheHour',
    'ExplicitFeedbackKept',
}
REQUIRED_MUTANTS['SMSLocalSink'] = {
    'AcceptExplicitDeny',
    'AcceptImplicitDeny',
    'CommitAfterStorageFault',
    'ApplyRefusedRequest',
    'ReleasePoolMember',
    'DisassociateLastIdentity',
    'DeletePoolKeepsMembers',
    'AcceptRealNumber',
    'StoreSuccessForFailureNumber',
    'SendAcrossCountries',
    'PoolPicksAnyMember',
    'UnboundedSink',
    'FeedbackWithoutRequest',
    'NeverFailFeedback',
    'FailFeedbackEarly',
    'OverwriteExplicitFeedback',
    'ClockLeavesItsBound',
}
REQUIRED_SOURCE_SCOPES['SMSLocalSink'] = {
    'internal/aws/catalog/sms_voice.go',
    'internal/aws/catalog/sms_voice_events.go',
    'internal/aws/catalog/sms_voice_send.go',
    'internal/aws/catalog/sms_voice_test.go',
    'internal/aws/sms_events.go',
    'internal/aws/sms_events_test.go',
    'internal/aws/catalog/services_integration.go',
    'internal/aws/catalog/services_integration_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/openapi_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/pinpoint-sms-voice-v2.json',
    'internal/server/sms_sink.go',
    'internal/server/sms_sink_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/pinpoint-sms-voice-v2.json',
    'test/e2e/sms_messaging.py',
    'tools/console/src/sms-messaging.jsx',
    'tools/console/src/sms-messaging.mjs',
    'tools/console/test/sms-messaging.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/SMSLocalSink.tla',
    'formal/SMSLocalSink.cfg',
}

BASE_MODELS.add('AppSyncResolverPath')
BASE_INVARIANTS['AppSyncResolverPath'] = {
    'TypeOK',
    'ResolverOnSchemaField',
    'ResolverHasDataSource',
    'TemplatesWhereRequired',
    'StatusMatchesSchema',
    'NoStateWithoutAPI',
    'FailedSchemaKeepsDefinition',
    'FailedWriteFrame',
    'ApiIsolation',
}
REQUIRED_MUTANTS['AppSyncResolverPath'] = {
    'AcceptInvalidDocument',
    'DropFieldUnderResolver',
    'ResolverWithoutSchemaField',
    'ResolverWithoutDataSource',
    'DeleteDataSourceInUse',
    'RetypeUnderBareResolver',
    'BareResolverOnOtherSource',
    'SuccessWithoutDefinition',
    'KeepRowsOfDeletedApi',
    'FailedAttemptDropsDefinition',
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'CommitAfterStorageFailure',
    'DeleteEveryApi',
}
REQUIRED_SOURCE_SCOPES['AppSyncResolverPath'] = {
    'internal/aws/appsync_target.go',
    'internal/aws/appsync_target_test.go',
    'internal/aws/catalog/appsync_execute.go',
    'internal/aws/catalog/appsync_query.go',
    'internal/aws/catalog/appsync_resolver.go',
    'internal/aws/catalog/appsync_schema.go',
    'internal/aws/catalog/appsync_sdl.go',
    'internal/aws/catalog/appsync_test.go',
    'internal/aws/catalog/appsync_traffic.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/appsync.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_network.go',
    'internal/server/web/app.js',
    'test/e2e/appsync_resolver.py',
    'test/e2e/catalog_fixtures/appsync.json',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/appsync-resolvers.jsx',
    'tools/console/src/appsync-resolvers.mjs',
    'tools/console/src/catalog.jsx',
    'tools/console/test/appsync-resolvers.test.mjs',
}

BASE_MODELS.add('TransferServerPrincipals')
BASE_INVARIANTS['TransferServerPrincipals'] = {
    'NoOrphans',
    'RegionFrame',
    'DeniedFrame',
    'CountMatches',
    'KeysBelongToUsers',
    'ProviderMatch',
    'Quotas',
    'KeysSurviveCreate',
}
REQUIRED_MUTANTS['TransferServerPrincipals'] = {
    'IgnoreUserDeny',
    'SkipPassRoleOnUser',
    'SkipPassRoleOnAccess',
    'IgnoreKeyDeny',
    'UserOnDirectoryServer',
    'AccessOnManagedServer',
    'ExceedUserQuota',
    'ExceedKeyQuota',
    'ExceedAccessQuota',
    'ResetExistingUser',
    'KeepKeysOfDeletedUser',
    'StaleCountOnDelete',
    'KeyForMissingUser',
    'OrphanAccessesOnServerDelete',
    'OrphanUsersOnServerDelete',
    'CreateUserOnDeletedServer',
    'DeleteAccessInEveryRegion',
}
REQUIRED_SOURCE_SCOPES['TransferServerPrincipals'] = {
    'internal/aws/transfer_objects_test.go',
    'internal/aws/catalog/transfer_sftp_test.go',
    'internal/aws/catalog/transfer_sftp.go',
    'internal/aws/catalog/transfer_files.go',
    'internal/aws/transfer_objects.go',
    'internal/server/transfer_sftp_test.go',
    'test/e2e/transfer_sftp.py',
    'internal/aws/catalog/transfer_principals.go',
    'internal/aws/catalog/transfer_principals_test.go',
    'internal/aws/catalog/services_migration.go',
    'internal/aws/catalog/services_migration_test.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/transfer.json',
    'test/e2e/catalog_fixtures/transfer.json',
    'test/e2e/transfer_users.py',
    'formal/TransferServerPrincipals.tla',
    'formal/TransferServerPrincipals.cfg',
}

BASE_MODELS.add('KeyspacesTypeUse')
BASE_INVARIANTS['KeyspacesTypeUse'] = {
    'TypeOK',
    'NoDanglingReference',
    'FreedOnDelete',
    'NestingBound',
    'ChildBound',
    'ParentBound',
    'TypesPerTableBound',
    'TablesPerTypeBound',
    'FailedWriteFrame',
}
REQUIRED_MUTANTS['KeyspacesTypeUse'] = {
    'DeleteTypeUsedByTable',
    'DeleteTypeUsedByType',
    'TableNamesUnknownType',
    'TypeNamesUnknownType',
    'KeepReferencesOfDeletedTable',
    'NestTypesTooDeep',
    'TooManyChildTypes',
    'TooManyParentTypes',
    'TooManyTypesPerTable',
    'CountOnlyAddedColumns',
    'TooManyTablesPerType',
    'IgnoreDeny',
    'CommitAfterStorageFailure',
    'StoreTableOfFailedCreate',
    'ShrinkTableMapOnKeyspaceDelete',
}
REQUIRED_SOURCE_SCOPES['KeyspacesTypeUse'] = {
    'internal/aws/catalog/keyspaces.go',
    'internal/aws/catalog/keyspaces_cql.go',
    'internal/aws/catalog/keyspaces_rows.go',
    'internal/aws/catalog/keyspaces_rows_test.go',
    'internal/aws/catalog/keyspaces_statement.go',
    'internal/aws/catalog/keyspaces_system.go',
    'internal/aws/catalog/keyspaces_types.go',
    'internal/server/keyspaces_cql_test.go',
    'test/e2e/keyspaces_cql.py',
    'internal/aws/catalog/keyspaces_test.go',
    'internal/aws/catalog/services_health.go',
    'internal/aws/catalog/services_health_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/keyspaces.json',
    'test/e2e/catalog_fixtures/keyspaces.json',
    'test/e2e/keyspaces_schema.py',
}
BASE_MODELS.add('AthenaQueryExecutions')
BASE_INVARIANTS['AthenaQueryExecutions'] = {
    'TypeOK',
    'AdmittedOnly',
    'ActiveWithinQuota',
    'RowsOnlyWhenSucceeded',
    'CancelledHasNoResult',
    'FailedHasNoResult',
    'TerminalStable',
    'NoOrphans',
    'OwnRegionRemoval',
    'PlainDeleteOnlyEmpty',
}
REQUIRED_MUTANTS['AthenaQueryExecutions'] = {
    'UnboundedClock',
    'StartWhenDenied',
    'StartUnsupportedStatement',
    'StartAfterStorageFailure',
    'StartWithoutManagedResults',
    'IgnoreActiveQuota',
    'ResultsBeforeCompletion',
    'StopKeepsResult',
    'FailedQueryKeepsRows',
    'StopFinishedExecution',
    'DeleteLeavesExecutions',
    'DeleteRemovesOtherRegion',
    'DeleteNonEmptyWithoutRecursive',
}
REQUIRED_SOURCE_SCOPES['AthenaQueryExecutions'] = {
    'internal/aws/catalog/athena_queries.go',
    'internal/aws/catalog/athena_sql.go',
    'internal/aws/catalog/athena_queries_test.go',
    'internal/aws/catalog/athena_sql_test.go',
    'internal/aws/catalog/athena_auth_test.go',
    'internal/aws/catalog/services_analytics.go',
    'internal/aws/catalog/models/athena.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'test/e2e/catalog_fixtures/athena.json',
    'test/e2e/athena_queries.py',
}
BASE_MODELS.add('CodeBuildBuildLifecycle')
BASE_INVARIANTS['CodeBuildBuildLifecycle'] = {
    'TypeOK',
    'LimitHolds',
    'TimeoutEnds',
    'TimedOutOnlyWhenLonger',
    'TerminalIsFinal',
    'StopOnlyWhileRunning',
    'DeletedWasComplete',
    'NumbersNeverReused',
}
REQUIRED_MUTANTS['CodeBuildBuildLifecycle'] = {
    'StartBeyondLimit',
    'RunPastTimeout',
    'TimeOutAtExactLength',
    'StoppedBuildResumes',
    'StopFinishedBuild',
    'DeleteRunningBuild',
    'ReuseNumberAfterDelete',
    'StopReadBehindClock',
    'ReadBeforeStart',
}
REQUIRED_SOURCE_SCOPES['CodeBuildBuildLifecycle'] = {
    'cmd/simulator/build_container_test.go',
    'cmd/simulator/build_flags.go',
    'internal/aws/build_agent.cjs',
    'internal/aws/build_agent.go',
    'internal/aws/build_browser.go',
    'internal/aws/build_browser_test.go',
    'internal/aws/build_containers.go',
    'internal/aws/build_containers_test.go',
    'internal/aws/build_host.go',
    'internal/aws/build_names.go',
    'internal/aws/build_names_test.go',
    'internal/aws/build_tasks.go',
    'internal/aws/build_tasks_test.go',
    'internal/aws/catalog/codebuild_builds.go',
    'internal/aws/catalog/codebuild_builds_test.go',
    'internal/aws/catalog/codebuild_buildspec.go',
    'internal/aws/catalog/codebuild_container.go',
    'internal/aws/catalog/codebuild_container_run.go',
    'internal/aws/catalog/codebuild_container_spec.go',
    'internal/aws/catalog/codebuild_container_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/codebuild.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/images/Dockerfile',
    'internal/aws/registry.go',
    'internal/aws/registry_layers.go',
    'internal/aws/registry_layers_test.go',
    'internal/aws/registry_test.go',
    'internal/aws/support_images.go',
    'internal/aws/worker_sdk_test.go',
    'test/e2e/catalog_fixtures/codebuild.json',
    'test/e2e/codebuild_builds.py',
}

BASE_MODELS.add('DevOpsGuruInsights')
BASE_INVARIANTS['DevOpsGuruInsights'] = {
    'TypeOK',
    'RefusedFrame',
    'RegionFrame',
    'NotFoundFrame',
    'FeedbackOnLiveInsight',
    'StatusFromClock',
    'ReadVisibility',
    'OneKind',
    'NewCustomerGate',
    'EndOfSupportRefusal',
}
REQUIRED_MUTANTS['DevOpsGuruInsights'] = {
    'DeleteIgnoresDecision',
    'FeedbackIgnoresDecision',
    'UpdateIgnoresDecision',
    'DeleteAcrossRegions',
    'UpdateEveryRegion',
    'DeleteFutureInsight',
    'FeedbackOnDeletedInsight',
    'DeleteKeepsFeedback',
    'ReportStatusIgnoringClock',
    'ShowDeletedInsight',
    'ShowFutureInsight',
    'MixCollectionKinds',
    'AcceptNewCustomers',
    'ServeReadAfterEndOfSupport',
    'WriteAfterEndOfSupport',
    'ReportUnknownReadOutcome',
}
REQUIRED_SOURCE_SCOPES['DevOpsGuruInsights'] = {
    'cmd/simulator/devopsguru_flag_test.go',
    'cmd/simulator/main.go',
    'internal/aws/catalog/devopsguru.go',
    'internal/aws/catalog/devopsguru_catalog.go',
    'internal/aws/catalog/devopsguru_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/devops-guru.json',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/server/sakura_provider.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/devops-guru.json',
    'test/e2e/devops_guru.py',
    'test/e2e/devops_guru_workflow.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/devops-guru.jsx',
    'tools/console/src/devops-guru.mjs',
    'tools/console/test/devops-guru.test.mjs',
}


# Amazon MemoryDB users, ACLs and clusters: membership, associations, quota, atomic refusal and Region isolation.
BASE_MODELS.add('MemoryDBClusterACL')
BASE_INVARIANTS['MemoryDBClusterACL'] = {
    'TypeOK',
    'DefaultOnlyOpenAccess',
    'MembersExist',
    'ClusterACLExists',
    'PlainUsesOpenAccess',
    'NodeQuota',
    'AssociateActive',
    'FailedWriteFrame',
    'RegionFrame',
}
REQUIRED_MUTANTS['MemoryDBClusterACL'] = {
    'CorruptNodeCount',
    'AdmitDefaultUser',
    'AddUnknownUser',
    'KeepDeletedUserInACL',
    'DeleteACLInUse',
    'PlainClusterCustomACL',
    'ExceedRegionNodes',
    'AssociateCreatingACL',
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'CommitInvalidInput',
    'CommitAfterStorageFailure',
    'DeleteUserInEveryRegion',
}
REQUIRED_SOURCE_SCOPES['MemoryDBClusterACL'] = {
    'internal/aws/catalog/redis.go',
    'internal/aws/catalog/redis_access.go',
    'formal/MemoryDBClusterACL.cfg',
    'formal/MemoryDBClusterACL.tla',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/memorydb.go',
    'internal/aws/catalog/memorydb_cluster.go',
    'internal/aws/catalog/memorydb_faults_test.go',
    'internal/aws/catalog/memorydb_test.go',
    'internal/aws/catalog/models/memorydb.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services_data_test.go',
    'internal/aws/catalog/store.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/memorydb.json',
    'test/e2e/memorydb_workflow.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/memorydb-clusters.jsx',
    'tools/console/src/memorydb-clusters.mjs',
    'tools/console/test/memorydb-clusters.test.mjs',
}


# Amazon EFS mount target placement, file system deletion and guarded writes.
BASE_MODELS.add('EFSMountTargets')
BASE_INVARIANTS['EFSMountTargets'] = {
    'TypeOK',
    'OneTargetPerZone',
    'OneVPCPerFileSystem',
    'UniqueAddress',
    'NoOrphans',
    'AuthorizedChange',
    'ValidatedChange',
}
REQUIRED_MUTANTS['EFSMountTargets'] = {
    'AllowSecondTargetInZone',
    'AllowSecondVPC',
    'ReuseAddress',
    'DeleteFileSystemWithTargets',
    'DeleteFileSystemWithAccessPoints',
    'MountTargetOnMissingFileSystem',
    'AccessPointOnMissingFileSystem',
    'CreateTargetWithoutAuthorization',
    'DeleteFileSystemWithoutAuthorization',
    'DeleteAccessPointWithoutAuthorization',
    'CommitInvalidMountTarget',
    'RefusedWriteClearsTargets',
}
REQUIRED_SOURCE_SCOPES['EFSMountTargets'] = {
    'internal/aws/catalog/efs_faults_test.go',
    'internal/aws/catalog/efs_files.go',
    'internal/aws/catalog/efs_files_test.go',
    'internal/aws/catalog/efs_policy.go',
    'formal/EFSMountTargets.cfg',
    'formal/EFSMountTargets.tla',
    'internal/aws/catalog/efs.go',
    'internal/aws/catalog/efs_access.go',
    'internal/aws/catalog/efs_mount.go',
    'internal/aws/catalog/efs_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/efs.json',
    'internal/aws/catalog/review_test.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services_data_test.go',
    'internal/aws/efs_network.go',
    'internal/aws/efs_network_test.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/efs.json',
    'test/e2e/efs_mount_targets.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/efs-file-systems.jsx',
    'tools/console/src/efs-file-systems.mjs',
    'tools/console/test/efs-file-systems.test.mjs',
}

BASE_MODELS.add('CloudFrontViewerRouting')
BASE_INVARIANTS['CloudFrontViewerRouting'] = {
    'TypeOK',
    'ExplicitOptIn',
    'CurrentInventory',
    'ReadOnly',
    'ExactDistribution',
    'NoViewerCredentials',
}
REQUIRED_MUTANTS['CloudFrontViewerRouting'] = {
    'IgnoreOptIn',
    'KeepStaleListener',
    'AcceptWrite',
    'SwitchDistribution',
    'ForwardCredentials',
}
REQUIRED_SOURCE_SCOPES['CloudFrontViewerRouting'] = {
    'cmd/simulator/local_browser.go',
    'cmd/simulator/local_browser_test.go',
    'cmd/simulator/local_sdk.go',
    'cmd/simulator/local_sdk_test.go',
    'cmd/simulator/main.go',
    'internal/aws/browser_endpoints.go',
    'internal/aws/cloudfront_names.go',
    'internal/aws/cloudfront_names_test.go',
    'internal/aws/cloudfront_viewers.go',
    'internal/aws/cloudfront_viewers_test.go',
    'internal/aws/cloudfront_waf.go',
    'internal/aws/cloudfront_waf_test.go',
    'internal/aws/provision/distribution.go',
    'internal/aws/provision/distribution_test.go',
    'internal/aws/service_routes.go',
    'internal/aws/service_routes_test.go',
}

BASE_MODELS.add('AWSServiceRouting')
BASE_INVARIANTS['AWSServiceRouting'] = {
    'TypeOK',
    'Authenticated',
    'OperatorDelegation',
    'AuthorizedSource',
    'SelectedOnce',
    'WorkerAdmitted',
    'OnlyWorkerSuccess',
}
REQUIRED_MUTANTS['AWSServiceRouting'] = {
    'SkipVerification',
    'AllowParticipant',
    'OmitTrust',
    'OmitPermission',
    'RetryLocally',
    'RunWithoutOperator',
    'AcceptForeignResult',
}
REQUIRED_SOURCE_SCOPES['AWSServiceRouting'] = {
    'rust/crates/hybrid/generate.py',
    'rust/crates/hybrid/src/universe.rs',
    'cmd/simulator/build_container_test.go',
    'cmd/simulator/build_flags.go',
    'cmd/simulator/companion.go',
    'cmd/simulator/companion_test.go',
    'cmd/simulator/main.go',
    'cmd/simulator/main_test.go',
    'cmd/simulator/support_test.go',
    'internal/aws/build_agent.cjs',
    'internal/aws/build_agent.go',
    'internal/aws/build_browser.go',
    'internal/aws/build_browser_test.go',
    'internal/aws/build_containers.go',
    'internal/aws/build_containers_test.go',
    'internal/aws/build_host.go',
    'internal/aws/build_names.go',
    'internal/aws/build_names_test.go',
    'internal/aws/build_tasks.go',
    'internal/aws/build_tasks_test.go',
    'internal/aws/catalog/codebuild_builds.go',
    'internal/aws/catalog/codebuild_container.go',
    'internal/aws/catalog/codebuild_container_run.go',
    'internal/aws/catalog/codebuild_logs.go',
    'internal/aws/catalog/codebuild_node.go',
    'internal/aws/catalog/codebuild_node_test.go',
    'internal/aws/catalog/codebuild_project_reader.go',
    'internal/aws/catalog/codebuild_session.go',
    'internal/aws/catalog/codebuild_source.go',
    'internal/aws/catalog/codebuild_source_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/cloudfront_names.go',
    'internal/aws/cloudfront_names_test.go',
    'internal/aws/codebuild_child.go',
    'internal/aws/codebuild_delegated.go',
    'internal/aws/codebuild_delegated_iam.go',
    'internal/aws/codebuild_logs.go',
    'internal/aws/codebuild_source.go',
    'internal/aws/codebuild_worker.go',
    'internal/aws/codebuild_worker_test.go',
    'internal/aws/completed_routes.go',
    'internal/aws/completed_routes_test.go',
    'internal/aws/delegation_routes.go',
    'internal/aws/delegation_routes_test.go',
    'internal/aws/emulator_addresses.go',
    'internal/aws/emulator_addresses_test.go',
    'internal/aws/emulator_log_events.go',
    'internal/aws/emulator_log_events_test.go',
    'internal/aws/emulator_resources.go',
    'internal/aws/emulator_resources_test.go',
    'internal/aws/emulator_stack.go',
    'internal/aws/emulator_stack_test.go',
    'internal/aws/entra_directory.go',
    'internal/aws/function_egress.go',
    'internal/aws/function_egress_test.go',
    'internal/aws/hosted_zones.go',
    'internal/aws/hosted_zones_test.go',
    'internal/aws/local_server.go',
    'internal/aws/provision_stacks.go',
    'internal/aws/registry.go',
    'internal/aws/registry_layers.go',
    'internal/aws/registry_layers_test.go',
    'internal/aws/registry_test.go',
    'internal/aws/role_calls.go',
    'internal/aws/role_calls_test.go',
    'internal/aws/routed_principal.go',
    'internal/aws/routed_principal_test.go',
    'internal/aws/routed_relay.go',
    'internal/aws/routed_relay_test.go',
    'internal/aws/service_routes.go',
    'internal/aws/service_routes_test.go',
    'internal/aws/signing_names.go',
    'internal/aws/sts_credentials.go',
    'internal/aws/sts_credentials_test.go',
    'internal/aws/sts_signature.go',
    'internal/aws/support.go',
    'internal/aws/support_settings.go',
    'internal/aws/support_test.go',
    'internal/aws/worker_dynamodb.go',
    'internal/aws/worker_s3.go',
    'internal/aws/worker_sdk.go',
    'internal/aws/worker_sdk_test.go',
    'internal/aws/worker_ssm.go',
    'internal/server/access.go',
    'internal/server/access_sdk.go',
    'internal/server/aws_routes_test.go',
    'internal/server/emulator_resources.go',
    'internal/server/sakura_provider.go',
    'internal/server/server.go',
    'test/e2e/codebuild_service_routes.py',
    'tools/codebuild-node/launch.py',
    'tools/codebuild-node/read.cjs',
    'rust/crates/aws/src/lib.rs',
    'rust/crates/hybrid/src/lib.rs',
    'cmd/simulator/companion_memory.go',
    'cmd/simulator/companion_memory_test.go',
    'internal/aws/progress.go',
    'internal/aws/progress_test.go',
}

BASE_MODELS.add('RoutedStackOwnership')
BASE_INVARIANTS['RoutedStackOwnership'] = {
    'NoForgottenLog',
    'SilenceKeepsStack',
    'SnapshotOwnership',
    'TypeOK',
    'BoundChangeIdentity',
    'ReadyPhysicalBindings',
    'PrevalidatedPolicy',
    'NoCrossAdoption',
    'VerifiedLoggingOwner',
    'AtomicPublication',
    'OwnLogRemoval',
    'FencedStackDeletion',
    'ExecutedOnce',
    'NoForgottenStack',
    'DeliveredDeletion',
}
REQUIRED_MUTANTS['RoutedStackOwnership'] = {
    'RollBackForForeignReply',
    'RollBackInSilence',
    'AdoptUnsentLog',
    'ForgetUnansweredPut',
    'PublishForeignMember',
    'PublishAmbiguousMember',
    'PublishStaleMember',
    'AcceptForeignChangeSet',
    'ExecuteForeignStack',
    'SkipPhysicalBinding',
    'CommitBeforeReady',
    'AcceptInvalidPolicy',
    'OverwriteExistingMatch',
    'TrustConflictingRead',
    'PublishBeforeVerification',
    'RemoveReplacedLog',
    'DeleteForeignStack',
    'DeleteWithLiveReceipt',
    'ForgetUnprovenStack',
    'ExecuteAgainBlindly',
    'TrustReviewedStack',
    'DeleteBeforeDelivery',
}
REQUIRED_SOURCE_SCOPES['RoutedStackOwnership'] = {
    'internal/aws/routed_stack_plan.go',
    'internal/aws/routed_stacks.go',
    'internal/aws/routed_stack_resources.go',
    'internal/aws/routed_edge.go',
    'internal/aws/routed_edge_plan.go',
    'internal/aws/routed_waf_logging.go',
    'internal/aws/edge_waf_policy.go',
    'internal/aws/routed_edge_test.go',
    'internal/aws/routed_stack_wait_test.go',
    'internal/aws/routed_waf_logging_test.go',
    'internal/aws/emulator_resources.go',
    'internal/aws/routed_stack_life_test.go',
}


BASE_MODELS.add('EntraApplicationGrant')
BASE_INVARIANTS['EntraApplicationGrant'] = {
    'UserReadAuthority',
    'TypeOK',
    'LocalDirectoryOnly',
    'OperatorOnlyChanges',
    'BoundReaderGrant',
    'GrantBeforeToken',
    'ClientCredentialsRequired',
    'RemovalRevokes',
    'ReadAuthority',
    'TemplateAuthority',
    'DiscardAuthority',
    'ExactReadback',
    'VerifiedBeforeOutput',
}
REQUIRED_MUTANTS['EntraApplicationGrant'] = {
    'AcceptOtherConsent',
    'InviteWithUserReadConsent',
    'DiscardRegistration',
    'DiscardTrustedApplication',
    'ReaderDiscards',
    'KeepDiscardedApp',
    'IgnoreUserConsent',
    'AdmitOtherListener',
    'ApplicationMayManage',
    'GrantWithoutPrincipal',
    'AcceptUnboundRole',
    'SkipRoleGrant',
    'SkipPassword',
    'AcceptMismatchedClient',
    'RetainRemovedToken',
    'RevokePeerTokens',
    'AcceptExpiredBearer',
    'AllowOtherObject',
    'SkipRecordMatch',
    'SkipVerification',
    'IgnorePrivateOutput',
    'ReaderInstantiates',
}
REQUIRED_SOURCE_SCOPES['EntraApplicationGrant'] = {
    'cmd/simulator/entra_graph.go',
    'cmd/simulator/entra_graph_invitation_test.go',
    'cmd/simulator/entra_graph_register.go',
    'cmd/simulator/local_identity_transport.go',
    'cmd/simulator/main.go',
    'cmd/simulator/handed_over.go',
    'internal/azure/entraclaims/identity.go',
    'internal/azure/entragraph/consent.go',
    'internal/azure/entragraph/consent_test.go',
    'internal/azure/entragraph/directory.go',
    'internal/azure/entragraph/graph.go',
    'internal/azure/entragraph/groups.go',
    'internal/azure/entragraph/groups_test.go',
    'internal/azure/entragraph/invitations.go',
    'internal/azure/entragraph/invitations_test.go',
    'internal/azure/entragraph/organization.go',
    'internal/azure/entragraph/principals.go',
    'internal/azure/entragraph/settings_test.go',
    'internal/azure/entragraph/templates.go',
    'internal/azure/entragraph/users.go',
    'internal/azure/entragraph/users_test.go',
}


BASE_MODELS.add('EntraTenantSignIn')
BASE_INVARIANTS['EntraTenantSignIn'] = {
    'TypeOK',
    'ConfigureAuthority',
    'AssignAuthority',
    'IdentifierUnique',
    'OpenRegistered',
    'SignIdentified',
    'SignRegistered',
    'SignAssigned',
    'SignSelected',
    'OwnKey',
    'FormConsumed',
    'FormKept',
    'CodeAfterOpen',
    'RetryReason',
    'DenyReason',
    'CodeReplaced',
}
REQUIRED_MUTANTS['EntraTenantSignIn'] = {
    'ReaderConfigures',
    'WriterAssignsUser',
    'TakeIdentifier',
    'OpenForAnyReply',
    'KeepMovedIdentifier',
    'KeepRemovedReply',
    'IgnoreAssignment',
    'IgnoreCertificate',
    'SignWithSharedKey',
    'AcceptEarlierCode',
    'KeepUsedCode',
    'KeepCurrentCode',
    'KeepSubmittedForm',
    'KeepExpiredForm',
    'OpenWithoutCertificate',
    'OpenAtZero',
    'ResetWaitingCode',
    'SignFirstRegistered',
    'SignForNewHolder',
    'AcceptOnlyCurrentCode',
    'DenyEarlierCode',
}
REQUIRED_SOURCE_SCOPES['EntraTenantSignIn'] = {
    'cmd/simulator/entra_graph.go',
    'cmd/simulator/entra_graph_signin.go',
    'cmd/simulator/entra_graph_signin_test.go',
    'cmd/simulator/neighbours_test.go',
    'internal/azure/entragraph/directory.go',
    'internal/azure/entragraph/graph.go',
    'internal/azure/entragraph/saml.go',
    'internal/azure/entragraph/settings.go',
    'internal/azure/entragraph/settings_test.go',
    'internal/azure/entragraph/state.go',
    'internal/azure/entragraph/templates.go',
    'internal/azure/entraidp/interactive.html',
    'internal/azure/entraidp/interactive_view.go',
    'internal/azure/entraidp/member.go',
    'internal/azure/entraidp/member_test.go',
    'internal/azure/entraidp/message.go',
    'internal/azure/entraidp/reply.go',
    'internal/azure/entraidp/tenant.go',
    'internal/azure/entraidp/tenant_test.go',
}


BASE_MODELS.add('EntraDirectorySAML')
BASE_INVARIANTS['EntraDirectorySAML'] = {
    'RenameAuthority',
    'ReceiptIdentity',
    'PolicyAuthority',
    'PolicyProjection',
    'TrustedEnrollment',
    'TypeOK',
    'PatchAuthority',
    'AssignmentAuthority',
    'ResourceBinding',
    'SignCurrent',
    'SignAssigned',
    'SignConfigured',
    'SigningAuthority',
    'ActivePin',
}
REQUIRED_MUTANTS['EntraDirectorySAML'] = {
    'ReaderRename',
    'ForeignReceipt',
    'WrongObjectPair',
    'AmbiguousLabel',
    'MissingPolicyRead',
    'UntrustedClaim',
    'MissingApplicationWrite',
    'ClientChoosesSP',
    'ForeignResource',
    'ReaderPatch',
    'WriterAssigns',
    'ForeignAssignment',
    'StaleOwner',
    'IgnoreUserGrant',
    'UnconfiguredSignOn',
    'ReaderIssuesKey',
    'ImplicitKey',
}
REQUIRED_SOURCE_SCOPES['EntraDirectorySAML'] = {
    'internal/azure/entragraph/settings.go',
    'internal/azure/entragraph/policies.go',
    'internal/azure/entraclaims/mapping.go',
    'cmd/simulator/entra_graph_register.go',
    'cmd/simulator/entra_graph.go',
    'cmd/simulator/entra_graph_saml.go',
    'cmd/simulator/entra_saml.go',
    'cmd/simulator/local_identity_transport.go',
    'internal/azure/entragraph/directory.go',
    'internal/azure/entragraph/graph.go',
    'internal/azure/entragraph/principals.go',
    'internal/azure/entragraph/saml.go',
    'internal/azure/entragraph/state.go',
    'internal/azure/entragraph/templates.go',
    'internal/azure/entraidp/fixture.go',
    'internal/azure/entraidp/interactive.go',
    'internal/azure/entragraph/certificates.go',
    'internal/azure/entraidp/saml.go',
    'internal/azure/entrasigning/certificate.go',
}


BASE_MODELS.add('DelegatedRoleRouting')
BASE_INVARIANTS['DelegatedRoleRouting'] = {
    'TypeOK',
    'ExplicitIssuer',
    'OnlyIssuedGrants',
    'ExactLiveGrant',
    'LocalSignedRequest',
    'ServiceBoundary',
    'NoBrowserControls',
    'OriginalIdentity',
    'PinnedDestination',
    'NoNativePrincipal',
    'NoFallback',
    'IssuerDecides',
}
REQUIRED_MUTANTS['DelegatedRoleRouting'] = {
    'EnableByWildcard',
    'SeparateIAMOwner',
    'RememberForeignGrant',
    'UnissuedRole',
    'WrongSession',
    'RetainExpired',
    'IgnoreLocalTLS',
    'UnsignedBinding',
    'AllowNativeService',
    'IgnoreServiceMismatch',
    'AllowReservedExtension',
    'AdmitBrowserControls',
    'ResignAsOperator',
    'SwitchSignedService',
    'ChangeTLSPeer',
    'PromoteRole',
    'FallbackOnRefusal',
    'VerifyInRouter',
    'TrustBadSignature',
    'OverrideIAMDenial',
    'AcceptUntrustedTLS',
}
REQUIRED_SOURCE_SCOPES['DelegatedRoleRouting'] = {
    'internal/aws/routed_role.go',
    'internal/aws/service_routes.go',
    'internal/aws/sts_signature.go',
    'internal/server/access_sdk.go',
    'internal/aws/routed_role_wait_test.go',
    'internal/aws/routed_role_test.go',
    'internal/aws/routed_principal.go',
    'internal/aws/routed_principal_test.go',
    'internal/aws/routed_relay.go',
    'internal/aws/routed_relay_test.go',
    'internal/aws/hosted_zones.go',
    'internal/aws/hosted_zones_test.go',
    'internal/aws/policy_conditions.go',
    'internal/aws/policy_conditions_test.go',
    'internal/aws/repeated_request.go',
    'internal/aws/repeated_request_test.go',
    'internal/aws/role_policies.go',
    'internal/aws/service_names.go',
    'internal/aws/service_names_test.go',
    'internal/aws/stack_operations.go',
    'internal/aws/stand_in_role.go',
    'internal/aws/stand_in_role_test.go',
}


BASE_MODELS.add('AWSDelegationPolicy')
BASE_INVARIANTS['AWSDelegationPolicy'] = {
    'TypeOK',
    'OpenDecided',
    'OpenKnown',
    'PermittedOwner',
    'GroupTogether',
    'StackOwner',
    'FeatureOptIn',
}
REQUIRED_MUTANTS['AWSDelegationPolicy'] = {
    'OpenUndecided',
    'ChooseBetweenOwners',
    'IgnoreUnknownName',
    'AnswerFromOtherOwner',
    'MoveGroupToTenka',
    'SplitStack',
    'ExposeWithoutImplementer',
    'ExposeByDefault',
}
REQUIRED_SOURCE_SCOPES['AWSDelegationPolicy'] = {
    'rust/crates/hybrid/generate.py',
    'rust/crates/hybrid/src/lib.rs',
    'rust/crates/hybrid/src/universe.rs',
    'cmd/simulator/delegation_test.go',
    'cmd/simulator/main.go',
    'cmd/simulator/main_test.go',
    'go.mod',
    'go.sum',
    'internal/aws/default_delegation.cedar',
    'internal/aws/default_delegation_browser.cedar',
    'internal/aws/delegation/policy.go',
    'internal/aws/delegation/policy_test.go',
    'internal/aws/delegation/syntax.go',
    'internal/aws/delegation/syntax_test.go',
    'internal/aws/delegation_file_other.go',
    'internal/aws/delegation_file_unix.go',
    'internal/aws/delegation_file_unix_test.go',
    'internal/aws/delegation_routes.go',
    'internal/aws/delegation_routes_test.go',
    'internal/aws/provision/template.go',
    'internal/aws/service_routes.go',
    'internal/aws/signing_names.go',
}


BASE_MODELS.add('FederatedPoolSignIn')
BASE_INVARIANTS['FederatedPoolSignIn'] = {
    'RefusedAfterRestore',
    'TypeOK',
    'ValidAnswerOnly',
    'OwnBrowserOnly',
    'TriggerObeyed',
    'OneUse',
    'LiftIsMarked',
    'CodeAfterRestore',
    'ChoiceStays',
}
REQUIRED_MUTANTS['FederatedPoolSignIn'] = {
    'AcceptEmptyStranger',
    'TakeAfterRefusal',
    'CountCodeBeforeRestore',
    'GiveUpRestore',
    'UnmarkFailedRecovery',
    'AcceptInvalidAnswer',
    'AcceptAnyBrowser',
    'IgnoreTrigger',
    'KeepUsedRequest',
    'LiftWithoutMark',
    'ReturnCodeBeforeRestore',
    'OverwriteOperatorChoice',
}
REQUIRED_SOURCE_SCOPES['FederatedPoolSignIn'] = {
    'cmd/simulator/local_browser.go',
    'cmd/simulator/local_browser_test.go',
    'cmd/simulator/local_signin.go',
    'cmd/simulator/main.go',
    'internal/aws/browser_endpoints.go',
    'internal/aws/browserroute/handler.go',
    'internal/aws/cognitoidp/federated_claims.go',
    'internal/aws/cognitoidp/federated_claims_test.go',
    'internal/aws/cognitoidp/federated_import.go',
    'internal/aws/cognitoidp/federated_import_test.go',
    'internal/aws/cognitoidp/federated_link.go',
    'internal/aws/cognitoidp/federated_link_test.go',
    'internal/aws/cognitoidp/federated_logout.go',
    'internal/aws/cognitoidp/federated_signin.go',
    'internal/aws/cognitoidp/federated_signin_test.go',
    'internal/aws/cognitoidp/federated_user.go',
    'internal/aws/cognitoidp/federation_metadata.go',
    'internal/aws/cognitoidp/hosted_browser.go',
    'internal/aws/cognitoidp/hosted_completion.go',
    'internal/aws/cognitoidp/hosted_logout.go',
    'internal/aws/cognitoidp/hosted_saml.go',
    'internal/aws/delegation_routes.go',
    'internal/aws/provision_channel.go',
    'internal/aws/routed_federation_test.go',
    'internal/aws/routed_import_test.go',
    'internal/aws/routed_pool_mfa.go',
    'internal/aws/routed_role.go',
    'internal/aws/routed_signin.go',
    'internal/aws/routed_signin_test.go',
    'internal/aws/routed_signin_unix_test.go',
    'internal/aws/routed_stacks.go',
    'internal/aws/service_routes.go',
}


BASE_MODELS.add('StackPreparation')
BASE_INVARIANTS['StackPreparation'] = {
    'ServedStack',
    'TypeOK',
    'VerifiedFirst',
    'CallerReads',
    'CallerSigns',
    'MinimalChange',
    'NoGapSent',
    'OriginalReadback',
    'PinnedAnswer',
    'HonestAnswer',
    'AnsweredBeforeAck',
    'OwnPoolOnly',
    'GenuineDisplaces',
}
REQUIRED_MUTANTS['StackPreparation'] = {
    'DisplaceForAnotherHost',
    'AnswerDuringEarlierWork',
    'AskOnlyForHidden',
    'SendWithoutQueue',
    'ForgetVerification',
    'AnswerRemovalUnconfirmed',
    'SkipVerification',
    'ReadAsOperator',
    'RecordOperatorRead',
    'SignAsOperator',
    'RewriteEveryTemplate',
    'SendWithGap',
    'ReturnPreparedTemplate',
    'AnswerAnyHost',
    'ReportFailureAsSuccess',
    'AcknowledgeFirst',
    'ApplyToForeignPool',
    'ForgetPresentTemplate',
    'TrustUnfinishedStack',
    'DisplaceByForgery',
    'AnswerForgery',
}
REQUIRED_SOURCE_SCOPES['StackPreparation'] = {
    'cmd/simulator/build_flags.go',
    'cmd/simulator/function_container_test.go',
    'cmd/simulator/main.go',
    'internal/aws/build_tasks.go',
    'internal/aws/build_tasks_test.go',
    'internal/aws/function_containers.go',
    'internal/aws/function_containers_test.go',
    'internal/aws/function_egress.go',
    'internal/aws/function_egress_test.go',
    'internal/aws/function_environment.go',
    'internal/aws/function_image_update.go',
    'internal/aws/function_image_update_test.go',
    'internal/aws/function_runtime.go',
    'internal/aws/function_runtime_test.go',
    'internal/aws/function_source.go',
    'internal/aws/function_source_test.go',
    'internal/aws/hosted_zones.go',
    'internal/aws/hosted_zones_test.go',
    'internal/aws/policy_conditions.go',
    'internal/aws/policy_conditions_test.go',
    'internal/aws/provision/api_resource.go',
    'internal/aws/provision/api_resource_test.go',
    'internal/aws/provision/bucket_deployment.go',
    'internal/aws/provision/bucket_deployment_test.go',
    'internal/aws/provision/content_types.txt',
    'internal/aws/provision/distribution.go',
    'internal/aws/provision/distribution_test.go',
    'internal/aws/provision/fault.go',
    'internal/aws/provision/function_image.cjs',
    'internal/aws/provision/function_image.go',
    'internal/aws/provision/idle_layer.go',
    'internal/aws/provision/function_image_test.go',
    'internal/aws/provision/idle_layer_test.go',
    'internal/aws/provision/node.go',
    'internal/aws/provision/node_compat.cjs',
    'internal/aws/provision/node_crypto.cjs',
    'internal/aws/provision/node_egress.cjs',
    'internal/aws/provision/node_fetch.cjs',
    'internal/aws/provision/node_stream.cjs',
    'internal/aws/provision/node_test.go',
    'internal/aws/provision/node_web_streams.cjs',
    'internal/aws/provision/pydantic_core.py',
    'internal/aws/provision/python.go',
    'internal/aws/provision/python_pkgutil.py',
    'internal/aws/provision/python_runtime.py',
    'internal/aws/provision/python_test.go',
    'internal/aws/provision/table_index.go',
    'internal/aws/provision/table_index_test.go',
    'internal/aws/provision/record_name.go',
    'internal/aws/provision/record_name_test.go',
    'internal/aws/provision/senders.go',
    'internal/aws/provision/state_machine.go',
    'internal/aws/provision/state_machine_test.go',
    'internal/aws/provision/subject.go',
    'internal/aws/provision/subject_test.go',
    'internal/aws/provision/template.go',
    'internal/aws/provision/template_test.go',
    'internal/aws/provision/values.go',
    'internal/aws/provision/web_acl.go',
    'internal/aws/provision/web_acl_test.go',
    'internal/aws/provision_channel.go',
    'internal/aws/provision_deployment.go',
    'internal/aws/provision_deployment_test.go',
    'internal/aws/provision_paths_test.go',
    'internal/aws/provision_permissions_test.go',
    'internal/aws/provision_requests_test.go',
    'internal/aws/provision_stacks.go',
    'internal/aws/provision_stacks_test.go',
    'internal/aws/provision_starter.go',
    'internal/aws/provision_starter_test.go',
    'internal/aws/provision_url.go',
    'internal/aws/provision_url_test.go',
    'internal/aws/provision_table_index.go',
    'internal/aws/provision_table_index_test.go',
    'internal/aws/provision_web_acl.go',
    'internal/aws/provision_web_acl_test.go',
    'internal/aws/provision_web_acl_update_test.go',
    'internal/aws/publiclayer/layer.go',
    'internal/aws/publiclayer/layer_test.go',
    'internal/aws/publiclayer/layers.json',
    'internal/aws/registry.go',
    'internal/aws/registry_layers.go',
    'internal/aws/registry_layers_test.go',
    'internal/aws/registry_test.go',
    'internal/aws/role_calls.go',
    'internal/aws/role_calls_test.go',
    'internal/aws/role_policies.go',
    'internal/aws/role_policies_test.go',
    'internal/aws/routed_role.go',
    'internal/aws/routed_role_test.go',
    'internal/aws/routed_role_wait_test.go',
    'internal/aws/routed_stacks.go',
    'internal/aws/service_routes.go',
    'internal/aws/stack_operations.go',
    'internal/aws/stand_in_role.go',
    'internal/aws/stand_in_role_test.go',
    'tools/aws-public-layers/catalog.py',
}


BASE_MODELS.add('RoutedPoolMFA')
BASE_INVARIANTS['RoutedPoolMFA'] = {
    'SilenceKeepsStack',
    'TypeOK',
    'ExplicitCreate',
    'NewPoolOnly',
    'EmptyInventory',
    'AcknowledgedWrite',
    'ExactReadback',
    'RollbackFence',
}
REQUIRED_MUTANTS['RoutedPoolMFA'] = {
    'RollBackForForeignReply',
    'RollBackInSilence',
    'AllowIndirectCreate',
    'AdoptExistingPool',
    'AcceptForeignStack',
    'IgnorePhysicalID',
    'CrossRegion',
    'PermitAppClient',
    'IgnoreNextPage',
    'TrustDeniedWrite',
    'PublishOnWrite',
    'IgnoreReturnedMode',
    'AcceptDisabledSoftware',
    'AcceptExtraFactor',
    'DeleteAnotherStack',
    'ForgetFailedCleanup',
    'AbortUnnamedStack',
}
REQUIRED_SOURCE_SCOPES['RoutedPoolMFA'] = {
    'internal/aws/routed_pool_mfa.go',
    'internal/aws/routed_role.go',
    'internal/aws/routed_stacks.go',
    'internal/aws/routed_stack_resources.go',
    'internal/aws/service_routes.go',
    'internal/aws/routed_pool_mfa_test.go',
    'internal/aws/routed_stack_life_test.go',
}

BASE_MODELS.add('LocalBrowserAdmission')
BASE_INVARIANTS['LocalBrowserAdmission'] = {
    'CredentialAdmission',
    'GatewayInventory',
    'TypeOK',
    'OneBinding',
    'ScopedNavigation',
    'EnrolledSigner',
}
REQUIRED_MUTANTS['LocalBrowserAdmission'] = {
    'LogoutWithoutSignIn',
    'DropDelete',
    'DropPatch',
    'RequireBody',
    'AcceptAnyBody',
    'IgnoreViewerBinding',
    'AllowUnissuedBearer',
    'AllowExpiredBearer',
    'AllowOtherGrants',
    'AllowAmbiguousGateway',
    'AllowDisabledGateway',
    'DropHTTPGateway',
    'ReplaceBinding',
    'IgnoreOptIn',
    'AcceptOffsiteReturn',
    'AllowUnbound',
    'IgnoreSigner',
}
REQUIRED_SOURCE_SCOPES['LocalBrowserAdmission'] = {
    'cmd/simulator/entra_saml.go',
    'cmd/simulator/entra_saml_test.go',
    'cmd/simulator/local_browser.go',
    'cmd/simulator/local_browser_test.go',
    'cmd/simulator/local_identity_transport.go',
    'cmd/simulator/local_sdk.go',
    'internal/aws/browser_endpoints.go',
    'internal/aws/browser_endpoints_test.go',
    'internal/aws/browser_outside.go',
    'internal/aws/browser_outside_test.go',
    'internal/aws/browserroute/exchange.go',
    'internal/aws/browserroute/handler.go',
    'internal/aws/browserroute/handler_test.go',
    'internal/aws/cognitoidp/hosted_browserroute_test.go',
    'internal/aws/cognitoidp/hosted_entra_email_test.go',
    'internal/aws/service_routes.go',
    'internal/azure/entraidp/fixture.go',
    'internal/azure/entraidp/interactive.go',
    'internal/azure/entraidp/interactive_test.go',
    'internal/azure/entraidp/saml.go',
    'cmd/simulator/open-browser.sh',
    'cmd/simulator/open_browser_test.go',
}

BASE_MODELS.add('DelegatedProviderLifecycle')
BASE_INVARIANTS['DelegatedProviderLifecycle'] = {
    'DeferredDeadline',
    'TypeOK',
    'ExactLayer',
    'VerifiedReply',
    'SingleDelivery',
    'FunctionDeadline',
    'CallbackDeadline',
}
REQUIRED_MUTANTS['DelegatedProviderLifecycle'] = {
    'ChargeDependencyWait',
    'RenewDeferredClaim',
    'SubstituteLayer',
    'AcceptUnverified',
    'SkipBarrier',
    'Redeliver',
    'IgnoreTimeout',
    'UseGenericWait',
    'IgnoreShortWait',
    'AcceptExcessiveWait',
}
REQUIRED_SOURCE_SCOPES['DelegatedProviderLifecycle'] = {
    'tools/aws-emulator-provider/Cargo.toml',
    'tools/aws-emulator-provider/Dockerfile',
    'tools/aws-emulator-provider/README.md',
    'tools/aws-emulator-provider/check-stack.sh',
    'tools/aws-emulator-provider/codebuild-scalar-commands.patch',
    'tools/aws-emulator-provider/dependencies.txt',
    'tools/aws-emulator-provider/guest/compiler.patch',
    'tools/aws-emulator-provider/guest/guest-waiters.patch',
    'tools/aws-emulator-provider/guest/host-budget.patch',
    'tools/aws-emulator-provider/guest/origin-transport.patch',
    'tools/aws-emulator-provider/guest/python-guest.patch',
    'tools/aws-emulator-provider/guest/worker-limits.patch',
    'tools/aws-emulator-provider/insights-policy.patch',
    'tools/aws-emulator-provider/layers.patch',
    'tools/aws-emulator-provider/node-invocation.patch',
    'tools/aws-emulator-provider/prepare.py',
    'tools/aws-emulator-provider/provider-details.patch',
    'tools/aws-emulator-provider/provider-responses.patch',
    'tools/aws-emulator-provider/provider-timeout.patch',
    'tools/aws-emulator-provider/python-timers.patch',
    'tools/aws-emulator-provider/scalable-target-tags.patch',
    'tools/aws-emulator-provider/software-mfa.patch',
    'tools/aws-emulator-provider/test_prepare.py',
    'tools/aws-emulator-provider/verify-lock.py',
}
BASE_MODELS.add('FleetWiseVehicles')
BASE_INVARIANTS['FleetWiseVehicles'] = {
    'TypeOK',
    'RefusedFrame',
    'AuthorizedOnly',
    'ModelInCatalog',
    'DecoderInModel',
    'VehicleNeedsActive',
    'VehicleDecoded',
    'FleetMembersLive',
    'CampaignMovesOnly',
    'CampaignSignalsKnown',
    'CampaignTargetLive',
}
REQUIRED_MUTANTS['FleetWiseVehicles'] = {
    'RefusalChangesCatalog',
    'IgnoreVehicleDeny',
    'RemoveUsedSignal',
    'ModelNodeOutsideCatalog',
    'DecodeOutsideModel',
    'DropDecodedNode',
    'VehicleWithDraftModel',
    'VehicleWithUndecodedSignal',
    'DeleteDecoderInUse',
    'DeleteFleetWithVehicles',
    'VehicleDeleteKeepsMembership',
    'UndocumentedCampaignMove',
    'CampaignUnknownSignal',
    'RemoveCampaignSignal',
    'DeleteTargetedVehicle',
}
REQUIRED_SOURCE_SCOPES['FleetWiseVehicles'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/fleetwise.go',
    'internal/aws/catalog/fleetwise_telemetry.go',
    'internal/aws/catalog/fleetwise_test.go',
    'internal/aws/catalog/models/iotfleetwise.json',
    'internal/aws/catalog/openapi_test.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/fleetwise_delivery.go',
    'internal/aws/service_role.go',
    'internal/server/iotfleetwise_telemetry_test.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/iotfleetwise.json',
    'test/e2e/iotfleetwise_campaigns.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/fleetwise-campaigns.jsx',
    'tools/console/src/fleetwise-campaigns.mjs',
    'tools/console/test/fleetwise-campaigns.test.mjs',
}

BASE_MODELS.add('IdentityCenterAssignments')
BASE_INVARIANTS['IdentityCenterAssignments'] = {
    'TypeOK',
    'RefusedWriteFrame',
    'OutstandingBound',
    'HiddenUntilCreated',
    'DeleteAfterCreate',
    'ListedUntilDeleted',
    'NoAssignmentWithoutSet',
}
REQUIRED_MUTANTS['IdentityCenterAssignments'] = {
    'UnboundedClock',
    'CreateIgnoresDeny',
    'CreateOverExistingAssignment',
    'CreateInDeletedPermissionSet',
    'DeleteIgnoresDeny',
    'DeleteTwice',
    'DeletePermissionSetIgnoresDeny',
    'DropOutstandingLimit',
    'ListBeforeCreationSucceeds',
    'DeleteWhileCreating',
    'UnlistBeforeDeletionSucceeds',
    'DeletePermissionSetWithAssignments',
}
REQUIRED_SOURCE_SCOPES['IdentityCenterAssignments'] = {
    'internal/aws/catalog/identitycenter_assignments.go',
    'internal/aws/catalog/identitycenter_assignments_test.go',
    'internal/aws/catalog/services_security2.go',
    'internal/aws/catalog/services_security2_test.go',
    'internal/aws/catalog/models/sso-admin.json',
    'test/e2e/catalog_fixtures/sso-admin.json',
    'test/e2e/identitycenter_assignments.py',
    'formal/IdentityCenterAssignments.tla',
    'formal/IdentityCenterAssignments.cfg',
}

BASE_MODELS.add('ResourceExplorerNativeInventory')
BASE_INVARIANTS['ResourceExplorerNativeInventory'] = {
    'TypeOK',
    'Stored',
    'RegionIsolation',
    'NoRepeat',
    'NoGap',
}
REQUIRED_MUTANTS['ResourceExplorerNativeInventory'] = {
    'SkipNativeStores',
    'NativeIgnoresRegion',
    'NativeTokenLosesPosition',
    'InventNativeResource',
}
REQUIRED_SOURCE_SCOPES['ResourceExplorerNativeInventory'] = {
    'internal/aws/resource_explorer_inventory.go',
    'internal/aws/resource_explorer_inventory_test.go',
    'internal/aws/catalog/resource_explorer.go',
    'internal/aws/catalog/resource_explorer_native_test.go',
    'internal/server/resource_explorer_inventory_test.go',
    'formal/ResourceExplorerNativeInventory.tla',
    'formal/ResourceExplorerNativeInventory.cfg',
    'test/e2e/resource_explorer_teams.py',
}

BASE_MODELS.add('ManagedBlockchainProposals')
BASE_INVARIANTS['ManagedBlockchainProposals'] = {
    'TypeOK',
    'MemberLimit',
    'NetworkHasMember',
    'NoOrphans',
    'VotersAreSnapshot',
    'DecisionFollowsPolicy',
    'InvitationNeedsApproval',
    'FailedWriteFrame',
    'PeerFrame',
}
REQUIRED_MUTANTS['ManagedBlockchainProposals'] = {
    'IgnoreMemberLimit',
    'CommitDeniedVote',
    'LateMemberVotes',
    'ApproveOnTie',
    'SkipRejection',
    'InviteWithoutApproval',
    'RemoveLastMember',
    'DeleteLastMemberKeepsNetwork',
    'DeleteLastMemberKeepsProposal',
    'CommitDeniedMember',
    'CommitDeniedProposal',
    'RejectIgnoresDenial',
    'VoteTouchesPeerRegion',
}
REQUIRED_SOURCE_SCOPES['ManagedBlockchainProposals'] = {
    'internal/aws/catalog/managedblockchain.go',
    'internal/aws/catalog/managedblockchain_node.go',
    'internal/aws/catalog/managedblockchain_proposal.go',
    'internal/aws/catalog/managedblockchain_test.go',
    'internal/aws/catalog/managedblockchain_proposal_test.go',
    'internal/aws/catalog/models/managedblockchain.json',
    'internal/aws/catalog/services_integration.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/managedblockchain.json',
    'test/e2e/managedblockchain_fabric.py',
    'test/e2e/managedblockchain_teams.py',
    'test/e2e/managedblockchain_browser.cjs',
    'tools/console/src/managedblockchain-fabric.jsx',
    'tools/console/src/managedblockchain-fabric.mjs',
    'tools/console/src/managedblockchain-invitations.jsx',
    'tools/console/test/managedblockchain-fabric.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('FISExperimentFault')
BASE_INVARIANTS['FISExperimentFault'] = {
    'TypeOK',
    'FaultOnlyWhileRunning',
    'RunningInjects',
    'ActiveQuota',
    'RefusedFrame',
    'DataPlaneMatches',
}
REQUIRED_MUTANTS['FISExperimentFault'] = {
    'UnboundedClock',
    'KeepFaultAfterStop',
    'InjectDuringPreview',
    'InjectForUnresolvedTarget',
    'StartWithoutFaultWindow',
    'SkipActiveQuota',
    'StartWhenDenied',
    'StopWhenDenied',
    'ThrottleRecreatedStream',
    'ThrottlePastTheEnd',
}
REQUIRED_SOURCE_SCOPES['FISExperimentFault'] = {
    'internal/aws/catalog/fis_experiments.go',
    'internal/aws/catalog/fis_experiments_test.go',
    'internal/aws/catalog/kinesis_records.go',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/services_ops_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/fis.json',
    'test/e2e/catalog_fixtures/fis.json',
    'test/e2e/fis_experiment.py',
    'formal/FISExperimentFault.tla',
    'formal/FISExperimentFault.cfg',
}

# Amazon Comprehend document classifiers and classification jobs: authorization, PassRole, model storage, Region and output.
BASE_MODELS.add('ComprehendClassification')
BASE_INVARIANTS['ComprehendClassification'] = {
    'TypeOK',
    'TrainedHasModel',
    'CreateNeedsPassRole',
    'InUseChangesNothing',
    'DeniedStartFrame',
    'RefusedStartFrame',
    'CompletedWritesOneObject',
    'FailedJobWritesNothing',
    'JobsUseTrainedOwnRegion',
    'JobCap',
    'JobsAuthorized',
}
REQUIRED_MUTANTS['ComprehendClassification'] = {
    'CreateWithoutPassRole',
    'ReadTrainingDataBeforeAuthorization',
    'RetrainOnNameInUse',
    'StoreModelForFailedTraining',
    'KeepModelOnDelete',
    'LookupBeforeAuthorization',
    'UseAnotherRegionClassifier',
    'RunUntrainedClassifier',
    'IgnoreJobCap',
    'ReadInputOfRefusedJob',
    'WriteOutputOnFailure',
    'SkipOutputOnSuccess',
    'StartWithoutPermission',
}
REQUIRED_SOURCE_SCOPES['ComprehendClassification'] = {
    'internal/aws/catalog/comprehend_classifier.go',
    'internal/aws/catalog/comprehend_jobs.go',
    'internal/aws/catalog/comprehend_test.go',
    'internal/aws/catalog/services_ml.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/comprehend.json',
    'internal/aws/comprehend_s3.go',
    'internal/aws/comprehend_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/comprehend.json',
    'test/e2e/comprehend_classification.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/comprehend-classification.jsx',
    'tools/console/src/comprehend-classification.mjs',
    'tools/console/test/comprehend-classification.test.mjs',
    'formal/ComprehendClassification.tla',
    'formal/ComprehendClassification.cfg',
}

# Amazon Security Lake data lakes, log sources and subscribers.
BASE_MODELS.add('SecurityLakeSubscribers')
BASE_INVARIANTS['SecurityLakeSubscribers'] = {
    'TypeOK',
    'FailedWriteFrame',
    'SourceNeedsLake',
    'SubscriberNeedsLake',
    'SubscriberSourcesEnabled',
    'SourceQuota',
    'RegionIsolation',
    'DeleteLakeKeepsSettings',
}
REQUIRED_MUTANTS['SecurityLakeSubscribers'] = {
    'IgnoreDenyOnCreateSubscriber',
    'CommitInvalidSubscriber',
    'CommitAfterStorageFailure',
    'EnableWithoutLake',
    'CreateSubscriberWithoutLake',
    'CreateSubscriberWithUnknownSource',
    'UpdateSubscriberWithUnknownSource',
    'ExceedSubscriberSourceQuota',
    'UpdateAcrossRegions',
    'DeleteAcrossRegions',
    'CascadeLakeDelete',
}
REQUIRED_SOURCE_SCOPES['SecurityLakeSubscribers'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/securitylake.json',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/securitylake.go',
    'internal/aws/catalog/securitylake_access.go',
    'internal/aws/catalog/securitylake_lake.go',
    'internal/aws/catalog/securitylake_records.go',
    'internal/aws/catalog/securitylake_sources.go',
    'internal/aws/catalog/securitylake_subscribers.go',
    'internal/aws/catalog/securitylake_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_security2.go',
    'internal/aws/securitylake_store.go',
    'internal/aws/securitylake_store_test.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/securitylake.json',
    'test/e2e/securitylake_workflow.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/security-lake.jsx',
    'tools/console/src/security-lake.mjs',
    'tools/console/test/security-lake.test.mjs',
}

BASE_MODELS.add('DMSFullLoadCheckpoint')
BASE_INVARIANTS['DMSFullLoadCheckpoint'] = {
    'TypeOK',
    'RefusedChangesNothing',
    'DeniedNeverRuns',
    'StartOnce',
    'FirstRunStarts',
    'ErrorKeepsTarget',
    'CompletedHoldsSource',
    'ResumeSkipsCompleted',
    'FullRunTriesAll',
    'StatusMatchesCheckpoint',
}
REQUIRED_MUTANTS['DMSFullLoadCheckpoint'] = {
    'MarkTablesOnRefusal',
    'IgnoreIAMDecision',
    'RepeatStartReplication',
    'WriteErroredTable',
    'CompleteWithoutWriting',
    'ResumeReloadsCompleted',
    'ReloadSkipsCompleted',
    'FailWhenAnyTableErrors',
    'ResumeOnFirstRun',
}
REQUIRED_SOURCE_SCOPES['DMSFullLoadCheckpoint'] = {
    'internal/aws/catalog/dms_endpoints.go',
    'internal/aws/catalog/dms_lifecycle_test.go',
    'internal/aws/catalog/dms_migrate.go',
    'internal/aws/catalog/dms_replication.go',
    'internal/aws/catalog/dms_replication_test.go',
    'internal/aws/catalog/dms_tasks.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/dms.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_ops2.go',
    'internal/aws/catalog/services_ops2_test.go',
    'internal/aws/dms_bridge.go',
    'internal/aws/dms_bridge_test.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/dms.json',
    'test/e2e/dms_full_load.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/dms-replication.jsx',
    'tools/console/src/dms-replication.mjs',
    'tools/console/test/dms-replication.test.mjs',
}
BASE_MODELS.add('OpenSearchDocumentStore')
BASE_INVARIANTS['OpenSearchDocumentStore'] = {
    'TypeOK',
    'IndexNeedsDomain',
    'DocsNeedIndex',
    'EndpointNeverReused',
    'DeniedChangesNothing',
    'StaleEndpointServesNothing',
    'StrictMapping',
    'RegionFrame',
    'SearchShowsStored',
}
REQUIRED_MUTANTS['OpenSearchDocumentStore'] = {
    'DeleteDomainKeepsIndex',
    'DeleteIndexKeepsDocuments',
    'CreateIndexWithoutDomain',
    'ReuseEndpointOnRecreation',
    'PutIgnoresDenial',
    'SearchIgnoresDenial',
    'DeleteDomainIgnoresDenial',
    'ServeAnyCreation',
    'StoreUnmappedField',
    'DeleteDomainInEveryRegion',
    'SearchAcrossRegions',
}
REQUIRED_SOURCE_SCOPES['OpenSearchDocumentStore'] = {
    'formal/OpenSearchDocumentStore.cfg',
    'formal/OpenSearchDocumentStore.tla',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/opensearch.json',
    'internal/aws/catalog/models/opensearchserverless.json',
    'internal/aws/catalog/opensearch.go',
    'internal/aws/catalog/opensearch_collection.go',
    'internal/aws/catalog/opensearch_config.go',
    'internal/aws/catalog/opensearch_domain.go',
    'internal/aws/catalog/opensearch_serverless.go',
    'internal/aws/catalog/opensearch_serverless_test.go',
    'internal/aws/catalog/opensearch_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_analytics.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/opensearch.json',
    'test/e2e/catalog_fixtures/opensearchserverless.json',
    'test/e2e/opensearch_documents.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/opensearch.jsx',
    'tools/console/src/opensearch.mjs',
    'tools/console/test/opensearch.test.mjs',
}

BASE_MODELS.add('PersonalizePopularity')
BASE_INVARIANTS['PersonalizePopularity'] = {
    'TypeOK',
    'DistinctUserRanking',
    'TrainingMinimum',
    'FailedTrainingKeepsNoRanking',
    'RefusalFrame',
    'IncrementalAfterFull',
    'RowCap',
    'CampaignNeedsSolution',
    'DeployedIsActive',
    'AnswerFromDeployedVersion',
}
REQUIRED_MUTANTS['PersonalizePopularity'] = {
    'CountRawInteractions',
    'TrainBelowMinimum',
    'KeepRankingOfFailedTraining',
    'FailedImportWritesData',
    'DeniedImportWritesData',
    'IncrementalBeforeFull',
    'IgnoreRowCap',
    'DeployFailedVersion',
    'RecommendFromLiveData',
    'DeleteSolutionWithCampaign',
}
REQUIRED_SOURCE_SCOPES['PersonalizePopularity'] = {
    'internal/aws/catalog/personalize.go',
    'internal/aws/catalog/personalize_test.go',
    'internal/aws/catalog/services_ml2.go',
    'internal/aws/catalog/services_ml2_test.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/personalize.json',
    'internal/aws/catalog/models/personalize-runtime.json',
    'internal/aws/personalize_s3.go',
    'internal/aws/personalize_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/personalize.json',
    'test/e2e/catalog_fixtures/personalize-runtime.json',
    'test/e2e/personalize_popularity.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/personalize.jsx',
    'tools/console/src/personalize.mjs',
    'tools/console/test/personalize.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# Storage Gateway local appliance: single-use activation keys, tape preconditions and barcodes.
BASE_MODELS.add('StorageGatewayAppliance')
BASE_INVARIANTS['StorageGatewayAppliance'] = {
    'TypeOK',
    'KeySingleUse',
    'KeyFreshAndRegional',
    'TapesNeedCachedVTL',
    'TapeRegion',
    'BarcodeOnce',
    'NoOrphanTapes',
    'ShutdownTakesNoWrite',
    'FileGatewayNeverShutDown',
    'DeniedChangesNothing',
}
REQUIRED_MUTANTS['StorageGatewayAppliance'] = {
    'AddTapeOutsideRegionSet',
    'ReuseUsedKey',
    'AcceptExpiredKey',
    'AcceptKeyOfOtherRegion',
    'CreateTapeWithoutCache',
    'CreateTapeOnFileGateway',
    'CreateTapeAcrossRegions',
    'ReuseDeletedBarcode',
    'DeleteGatewayKeepsTapes',
    'WriteToShutdownGateway',
    'ShutDownFileGateway',
    'IgnoreDenial',
}
REQUIRED_SOURCE_SCOPES['StorageGatewayAppliance'] = {
    'formal/StorageGatewayAppliance.cfg',
    'formal/StorageGatewayAppliance.tla',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/storagegateway.json',
    'internal/aws/catalog/nfs.go',
    'internal/aws/catalog/nfs_files.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/storagegateway.go',
    'internal/aws/catalog/storagegateway_faults_test.go',
    'internal/aws/catalog/storagegateway_files.go',
    'internal/aws/catalog/storagegateway_media.go',
    'internal/aws/catalog/storagegateway_media_test.go',
    'internal/aws/catalog/storagegateway_review_test.go',
    'internal/aws/catalog/storagegateway_test.go',
    'internal/aws/storagegateway_objects.go',
    'internal/server/server.go',
    'internal/server/storagegateway_activation.go',
    'internal/server/storagegateway_activation_test.go',
    'internal/server/storagegateway_nfs_test.go',
    'internal/server/web/app.js',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/storagegateway.json',
    'test/e2e/storagegateway_appliance.py',
    'test/e2e/storagegateway_nfs.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/storagegateway.jsx',
    'tools/console/src/storagegateway.mjs',
    'tools/console/test/storagegateway.test.mjs',
}

BASE_MODELS.add('CodeGuruProfilerAggregates')
BASE_INVARIANTS['CodeGuruProfilerAggregates'] = {
    'TypeOK',
    'RefusedPostFrame',
    'TokenOnce',
    'DeleteCascade',
    'PeerFrame',
    'RetainedRead',
    'DeniedRead',
}
REQUIRED_MUTANTS['CodeGuruProfilerAggregates'] = {
    'ClockPastBound',
    'IgnoreDeny',
    'CommitInvalidPost',
    'PostWithoutGroup',
    'IgnoreProfileToken',
    'KeepAggregatesOnDelete',
    'WriteToPeerRegion',
    'ReadExpiredAggregates',
    'LeakDeniedRead',
}
REQUIRED_SOURCE_SCOPES['CodeGuruProfilerAggregates'] = {
    'internal/aws/catalog/codeguruprofiler_profiles.go',
    'internal/aws/catalog/codeguruprofiler_profiles_test.go',
    'internal/aws/catalog/services_ml2.go',
    'internal/aws/catalog/services_ml2_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/codeguruprofiler.json',
    'test/e2e/catalog_fixtures/codeguruprofiler.json',
    'test/e2e/codeguruprofiler_agent.py',
    'formal/CodeGuruProfilerAggregates.tla',
    'formal/CodeGuruProfilerAggregates.cfg',
}

BASE_MODELS.add('DocDBClusterLifecycle')
BASE_INVARIANTS['DocDBClusterLifecycle'] = {
    'TypeOK',
    'DeniedFrame',
    'GuardedChange',
    'SnapshotQuota',
    'InstanceCap',
    'AutoStart',
    'StopHolds',
    'SnapshotsOutlive',
    'FinalWithDelete',
    'PeerIsolation',
}
REQUIRED_MUTANTS['DocDBClusterLifecycle'] = {
    'ClockEscapesBound',
    'IgnoreDenial',
    'StopWithoutAvailableInstance',
    'StartWhenNotStopped',
    'DeleteWithInstances',
    'SnapshotStoppedCluster',
    'AddToStoppedCluster',
    'RemoveFromStoppedCluster',
    'DeleteCreatingSnapshot',
    'IgnoreSnapshotQuota',
    'IgnoreInstanceCap',
    'NeverAutoStart',
    'AutoStartEarly',
    'CascadeSnapshotsOnDelete',
    'DropFinalSnapshot',
    'ReachPeerRegion',
}
REQUIRED_SOURCE_SCOPES['DocDBClusterLifecycle'] = {
    'internal/aws/catalog/docdb_aggregate.go',
    'internal/aws/catalog/docdb_bson.go',
    'internal/aws/catalog/docdb_bson_test.go',
    'internal/aws/catalog/docdb_documents.go',
    'internal/aws/catalog/docdb_query.go',
    'internal/aws/catalog/docdb_update.go',
    'internal/aws/catalog/docdb_wire.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/ports.go',
    'internal/aws/sts_ports.go',
    'internal/server/docdb_wire_test.go',
    'internal/server/local_ports.go',
    'internal/server/local_ports_test.go',
    'test/e2e/documentdb_wire.py',
    'internal/aws/catalog/aurora_snapshot.go',
    'internal/aws/catalog/docdb_lifecycle.go',
    'internal/aws/catalog/docdb_lifecycle_test.go',
    'internal/aws/catalog/models/rds.json',
    'internal/aws/catalog/neptune_lifecycle_test.go',
    'internal/aws/catalog/rds_instance_groups_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services_records_test.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/docdb.json',
    'test/e2e/catalog_fixtures/neptune.json',
    'test/e2e/catalog_fixtures/rds.json',
    'test/e2e/docdb_lifecycle.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/docdb-lifecycle.jsx',
    'tools/console/src/docdb-lifecycle.mjs',
    'tools/console/test/docdb-lifecycle.test.mjs',
}


# AWS Clean Rooms: authorized writes, ACTIVE memberships, rule-bound aggregation output and delete order.
BASE_MODELS.add('CleanRoomsProtectedQuery')
BASE_INVARIANTS['CleanRoomsProtectedQuery'] = {
    'TypeOK',
    'AuthorizedWrites',
    'QueryNeedsActiveMembership',
    'SuccessNeedsRuleAndAssociation',
    'SuppressedGroupsNeverReleased',
    'FailedQueryReleasesNothing',
    'RefusalFrame',
    'NoDanglingAssociation',
    'RuleNeedsTable',
    'CreatorLeavesOnlyAfterDeletion',
}
REQUIRED_MUTANTS['CleanRoomsProtectedQuery'] = {
    'JoinWithoutAuthorization',
    'AssociateWithoutAuthorization',
    'QueryWithoutAuthorization',
    'QueryWithoutActiveMembership',
    'SucceedWithoutRule',
    'SucceedWithoutAssociation',
    'SucceedOutsideTheRule',
    'SucceedWithoutReadableData',
    'ReleaseSuppressedGroups',
    'ReleaseOnFailure',
    'RefusalDropsAssociation',
    'DeleteTableWhileAssociated',
    'AssociateWithoutActiveMembership',
    'KeepRuleOfDeletedTable',
    'CreatorLeavesEarly',
}
REQUIRED_SOURCE_SCOPES['CleanRoomsProtectedQuery'] = {
    'internal/aws/catalog/cleanrooms.go',
    'internal/aws/catalog/cleanrooms_tables.go',
    'internal/aws/catalog/cleanrooms_sql.go',
    'internal/aws/catalog/cleanrooms_query.go',
    'internal/aws/catalog/cleanrooms_test.go',
    'internal/aws/catalog/cleanrooms_boundaries_test.go',
    'internal/aws/catalog/cleanrooms_faults_test.go',
    'internal/aws/catalog/cleanrooms_sql_test.go',
    'internal/aws/catalog/services_analytics2.go',
    'internal/aws/catalog/services_analytics2_test.go',
    'internal/aws/catalog/models/cleanrooms.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/cleanrooms_s3.go',
    'internal/aws/cleanrooms_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/cleanrooms.json',
    'test/e2e/cleanrooms_query.py',
    'formal/CleanRoomsProtectedQuery.tla',
    'formal/CleanRoomsProtectedQuery.cfg',
    'internal/aws/catalog/cleanrooms_review_test.go',
    'internal/aws/catalog/cleanrooms_methods_contract_test.go',
}


# Neptune Analytics graphs: quotas, lifecycle, protection, point-in-time snapshots and authorized writes.
BASE_MODELS.add('NeptuneGraphLifecycle')
BASE_INVARIANTS['NeptuneGraphLifecycle'] = {
    'TypeOK',
    'GraphQuota',
    'SnapshotQuota',
    'WritesNeedCompute',
    'ProtectedNotDeleted',
    'StopStartFollowDocs',
    'SnapshotIsPointInTime',
    'RestoreCopiesSnapshot',
    'DeniedChangesNothing',
}
REQUIRED_MUTANTS['NeptuneGraphLifecycle'] = {
    'WriteOutsideDomain',
    'CreateBeyondQuota',
    'SnapshotBeyondQuota',
    'WriteWithoutCompute',
    'WriteWithoutAuthorization',
    'DeleteProtectedGraph',
    'DeleteWithoutAuthorization',
    'StopFromStopped',
    'StartFromAvailable',
    'SnapshotFollowsWrites',
    'RestoreEmptyGraph',
}
REQUIRED_SOURCE_SCOPES['NeptuneGraphLifecycle'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/neptune-graph.json',
    'internal/aws/catalog/neptunegraph.go',
    'internal/aws/catalog/neptunegraph_boundaries_test.go',
    'internal/aws/catalog/neptunegraph_cypher.go',
    'internal/aws/catalog/neptunegraph_cypher_test.go',
    'internal/aws/catalog/neptunegraph_eval.go',
    'internal/aws/catalog/neptunegraph_snapshot.go',
    'internal/aws/catalog/neptunegraph_test.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/services_neptunegraph.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/neptune-graph.json',
    'test/e2e/neptune_graph.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/neptune-graphs.jsx',
    'tools/console/src/neptune-graphs.mjs',
    'tools/console/test/neptune-graphs.test.mjs',
}


# Amazon Location geofence evaluation: documented ENTER/EXIT transitions, retention, budgets and Region isolation.
BASE_MODELS.add('LocationGeofenceEvents')
BASE_INVARIANTS['LocationGeofenceEvents'] = {
    'TypeOK',
    'TransitionEvents',
    'MembershipCurrent',
    'RefusedFrame',
    'AuthorizedEvaluation',
    'EventBound',
    'PositionBudget',
    'RegionIsolation',
}
REQUIRED_MUTANTS['LocationGeofenceEvents'] = {
    'UnknownResult',
    'NeverExpireMembership',
    'ExitDeletedGeofence',
    'SkipEnterEvents',
    'KeepStaleMembership',
    'StoreRefusedPosition',
    'IgnoreDeny',
    'CommitInvalidInput',
    'UnboundedEventLog',
    'SkipPositionBudget',
    'WritePeerRegionLog',
}
REQUIRED_SOURCE_SCOPES['LocationGeofenceEvents'] = {
    'internal/aws/catalog/location_geofence.go',
    'internal/aws/catalog/location_geometry.go',
    'internal/aws/catalog/location_tracker.go',
    'internal/aws/catalog/location_test.go',
    'internal/aws/catalog/location_boundaries_test.go',
    'internal/aws/catalog/location_places.go',
    'internal/aws/catalog/location_places_test.go',
    'internal/aws/catalog/models/location.json',
    'internal/aws/catalog/services_network.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/server/location_events.go',
    'internal/server/location_events_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/location.json',
    'test/e2e/location_tracking.py',
    'tools/console/src/location-tracking.jsx',
    'tools/console/src/location-tracking.mjs',
    'tools/console/test/location-tracking.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

# Amazon Braket quantum tasks on the local SV1 backend: authorization, device and Region, result file and cap.
BASE_MODELS.add('BraketQuantumTasks')
BASE_INVARIANTS['BraketQuantumTasks'] = {
    'TypeOK',
    'DeniedCreateFrame',
    'RefusedCreateFrame',
    'CreatedWritesOneResult',
    'EveryTaskHasResult',
    'TasksOnServedSV1',
    'TasksAuthorized',
    'CancelChangesNothing',
    'TaskCap',
}
REQUIRED_MUTANTS['BraketQuantumTasks'] = {
    'SimulateBeforeAuthorization',
    'CreateWithoutPermission',
    'RunOtherDevices',
    'RunInUnservedRegion',
    'IgnoreTaskCap',
    'StoreTaskWhenResultRefused',
    'SkipResultFile',
    'CancelRemovesTask',
    'WriteTwoResults',
}
REQUIRED_SOURCE_SCOPES['BraketQuantumTasks'] = {
    'internal/aws/catalog/braket_tasks.go',
    'internal/aws/catalog/braket_tasks_test.go',
    'internal/aws/catalog/braket_circuit.go',
    'internal/aws/catalog/braket_circuit_test.go',
    'internal/aws/catalog/testdata/braket_reference.json',
    'internal/aws/catalog/braket_device_contract_test.go',
    'internal/aws/catalog/services_ops2.go',
    'internal/aws/catalog/services_ops2_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/braket.json',
    'internal/aws/braket_s3.go',
    'internal/aws/braket_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/braket.json',
    'test/e2e/braket_quantum_tasks.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/braket-tasks.jsx',
    'tools/console/src/braket-tasks.mjs',
    'tools/console/test/braket-tasks.test.mjs',
    'formal/BraketQuantumTasks.tla',
    'formal/BraketQuantumTasks.cfg',
}
BASE_MODELS.add('IoTJobExecutions')
BASE_INVARIANTS['IoTJobExecutions'] = {
    'TypeOK',
    'RefusedFrame',
    'AuthorizedOnly',
    'MembersLive',
    'TargetedOnly',
    'GroupLimit',
    'DeviceMovesOnly',
    'TerminalStable',
    'ForceToCancelInProgress',
    'VersionStep',
}
REQUIRED_MUTANTS['IoTJobExecutions'] = {
    'IgnoreMemberDeny',
    'IgnoreCreateDeny',
    'IgnoreDeviceDeny',
    'RefusalWritesMembers',
    'KeepMembersOfDeletedThing',
    'ExecutionForUntargetedThing',
    'NoGroupLimit',
    'UndocumentedDeviceMove',
    'StaleIncarnationUpdate',
    'CancelTerminalExecution',
    'CancelInProgressWithoutForce',
    'JobCancelIgnoresForce',
    'NoVersionBump',
}
REQUIRED_SOURCE_SCOPES['IoTJobExecutions'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/iot_jobs.go',
    'internal/aws/catalog/iot_jobs_test.go',
    'internal/aws/catalog/models/iot-jobs-data.json',
    'internal/aws/catalog/models/iot.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/services_edge.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/iot-jobs-data.json',
    'test/e2e/catalog_fixtures/iot.json',
    'test/e2e/iot_device_jobs.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/iot-jobs.jsx',
    'tools/console/src/iot-jobs.mjs',
    'tools/console/test/iot-jobs.test.mjs',
}

BASE_MODELS.add('AppConfigDeployments')
BASE_INVARIANTS['AppConfigDeployments'] = {
    'TypeOK',
    'OneInProgress',
    'RefusedFrame',
    'NumbersStrict',
    'NoReuse',
    'StopRules',
    'RevertRules',
    'PctMonotonic',
    'StoppedFrozen',
    'StoppedTerminal',
    'InUseIntact',
}
REQUIRED_MUTANTS['AppConfigDeployments'] = {
    'AllowSecondInProgress',
    'BurnNumberOnRefusedStart',
    'ReuseDeploymentNumber',
    'ReuseVersionNumber',
    'StopBakingWithoutRevert',
    'RevertOutsideWindow',
    'RevertNonLatest',
    'RollbackPercentageDrops',
    'StoppedPercentageKeepsGrowing',
    'StoppedDeploymentResumes',
    'DeleteInUseVersion',
    'DeleteInUseResource',
}
REQUIRED_SOURCE_SCOPES['AppConfigDeployments'] = {
    'internal/aws/catalog/appconfig.go',
    'internal/aws/catalog/appconfig_schema.go',
    'internal/aws/catalog/appconfig_test.go',
    'internal/aws/catalog/appconfig_schema_test.go',
    'test/e2e/appconfig_rollout.py',
    'test/e2e/catalog_fixtures/appconfig.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_management.go',
    'internal/aws/catalog/protocol.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/appconfig.json',
}


# Amazon Forecast dataset imports and dataset groups: refusal frames, authorization, limits, composition and Region isolation.
BASE_MODELS.add('ForecastDatasetImports')
BASE_INVARIANTS['ForecastDatasetImports'] = {
    'TypeOK',
    'RefusedFrame',
    'FailedKeepsData',
    'AuthorizedImport',
    'JobLimit',
    'UniqueNames',
    'JobsHaveDatasets',
    'GroupComposition',
    'RegionIsolation',
}
REQUIRED_MUTANTS['ForecastDatasetImports'] = {
    'UnknownJobStatus',
    'WriteDataOnRefusal',
    'WriteDataOnFailure',
    'IgnoreJobDenial',
    'IgnorePassRole',
    'IgnoreTagPermission',
    'SkipJobLimit',
    'ReplaceDuplicateName',
    'ImportIntoMissingDataset',
    'DeleteDatasetInUse',
    'AcceptOtherDomain',
    'AcceptTwoOfOneType',
    'WritePeerRegion',
}
REQUIRED_SOURCE_SCOPES['ForecastDatasetImports'] = {
    'internal/aws/catalog/forecast_baseline.go',
    'internal/aws/catalog/forecast_baseline_test.go',
    'internal/aws/catalog/forecast_import.go',
    'internal/aws/catalog/forecast_import_test.go',
    'internal/aws/catalog/services_ml2.go',
    'internal/aws/catalog/services_ml2_test.go',
    'internal/aws/catalog/models/forecast.json',
    'internal/aws/catalog/models/forecastquery.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/forecast_s3.go',
    'internal/aws/forecast_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/forecast.json',
    'test/e2e/catalog_fixtures/forecastquery.json',
    'test/e2e/forecast_import.py',
    'tools/console/src/forecast-imports.jsx',
    'tools/console/src/forecast-imports.mjs',
    'tools/console/test/forecast-imports.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('TwinMakerEntityGraph')
BASE_INVARIANTS['TwinMakerEntityGraph'] = {
    'TypeOK',
    'RefusedWriteFrame',
    'ComponentsValid',
    'ParentsValid',
    'PeerFrame',
    'DeniedRead',
}
REQUIRED_MUTANTS['TwinMakerEntityGraph'] = {
    'ParentOutsideDomain',
    'IgnoreDeny',
    'SkipRevalidation',
    'DeleteUsedType',
    'AcceptAbstractComponent',
    'AcceptMissingParent',
    'AllowParentCycle',
    'OrphanOnPlainDelete',
    'WriteToPeerRegion',
    'LeakDeniedRead',
}
REQUIRED_SOURCE_SCOPES['TwinMakerEntityGraph'] = {
    'internal/aws/catalog/iottwinmaker_model.go',
    'internal/aws/catalog/iottwinmaker_entity.go',
    'internal/aws/catalog/iottwinmaker_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/iottwinmaker.json',
    'test/e2e/catalog_fixtures/iottwinmaker.json',
    'test/e2e/iottwinmaker_entities.py',
    'formal/TwinMakerEntityGraph.tla',
    'formal/TwinMakerEntityGraph.cfg',
}


# End User Messaging Push: delivery status, retention, refusals, Region isolation and project cascade.
BASE_MODELS.add('PushLocalSink')
BASE_INVARIANTS['PushLocalSink'] = {
    'TypeOK',
    'SuccessOnlyWhenEnabled',
    'RecordsBounded',
    'RefusedChangesNothing',
    'RegionIsolation',
    'NoOrphans',
}
REQUIRED_MUTANTS['PushLocalSink'] = {
    'SucceedWithoutEnabledChannel',
    'KeepEveryRecord',
    'SendWithoutAuthorization',
    'SendInvalidRequest',
    'SendToMissingProject',
    'UpdateChannelWithoutAuthorization',
    'DeleteChannelWithoutAuthorization',
    'SendIntoOtherRegion',
    'KeepRecordsOfDeletedProject',
    'KeepChannelOfDeletedProject',
}
REQUIRED_SOURCE_SCOPES['PushLocalSink'] = {
    'internal/aws/catalog/pinpoint_push.go',
    'internal/aws/catalog/pinpoint_push_test.go',
    'internal/aws/catalog/services_integration.go',
    'internal/aws/catalog/models/pinpoint.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/server/push_sink.go',
    'internal/server/push_sink_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/pinpoint.json',
    'test/e2e/push_messaging.py',
}
BASE_MODELS.add('ConnectTaskContacts')
BASE_INVARIANTS['ConnectTaskContacts'] = {
    'TypeOK',
    'ValidContentOnly',
    'PublishedFlowOnly',
    'QueueCapacity',
    'FailedWriteFrame',
    'StopOnlyActive',
    'FlowEndsAtStart',
}
REQUIRED_MUTANTS['ConnectTaskContacts'] = {
    'StartOnSavedFlow',
    'IgnoreFlowDeny',
    'IgnoreContactDeny',
    'QueuePastCapacity',
    'StopIgnoresDeny',
    'StopExpiredTask',
    'ExpireLate',
    'StopRecordsFlowReason',
    'PublishInvalidContent',
}
REQUIRED_SOURCE_SCOPES['ConnectTaskContacts'] = {
    'internal/aws/catalog/connect_contacts.go',
    'internal/aws/catalog/connect_flows.go',
    'internal/aws/catalog/connect_contacts_test.go',
    'internal/aws/catalog/services_business.go',
    'internal/aws/catalog/services_business_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/connect.json',
    'test/e2e/catalog_fixtures/connect.json',
    'test/e2e/connect_tasks.py',
    'tools/console/src/connect-tasks.jsx',
    'tools/console/src/connect-tasks.mjs',
    'tools/console/test/connect-tasks.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

# Amazon Kendra documents: authorized, valid, bounded ingestion, index cascade, isolation and exact query answers.
BASE_MODELS.add('KendraIndexDocuments')
BASE_INVARIANTS['KendraIndexDocuments'] = {
    'TypeOK',
    'QuotaBound',
    'RefusedFrame',
    'NoOrphanDocuments',
    'IndexIsolation',
    'QueryAnswersStored',
}
REQUIRED_MUTANTS['KendraIndexDocuments'] = {
    'PutWithoutAuthorization',
    'PutInvalidBatch',
    'PutIntoMissingIndex',
    'IgnoreQuota',
    'DeleteWithoutAuthorization',
    'DropIndexKeepsDocuments',
    'DeleteFromEveryIndex',
    'QueryWithoutAuthorization',
    'QueryOtherIndex',
    'QueryMissesDocuments',
}
REQUIRED_SOURCE_SCOPES['KendraIndexDocuments'] = {
    'internal/aws/catalog/kendra_documents.go',
    'internal/aws/catalog/kendra_search.go',
    'internal/aws/catalog/kendra_test.go',
    'internal/aws/catalog/kendra_boundaries_test.go',
    'internal/aws/catalog/services_ml.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/kendra.json',
    'test/e2e/catalog_fixtures/kendra.json',
    'test/e2e/kendra_documents.py',
    'formal/KendraIndexDocuments.tla',
    'formal/KendraIndexDocuments.cfg',
    'internal/aws/catalog/kendra_faults_test.go',
    'internal/aws/catalog/openapi_test.go',
}

BASE_MODELS.add('LexDialogLifecycle')
BASE_INVARIANTS['LexDialogLifecycle'] = {
    'TypeOK',
    'DeniedFrame',
    'AliasTarget',
    'NeverFulfilled',
    'ElicitNext',
    'CloseComplete',
    'RetryBound',
    'GuardedChange',
}
REQUIRED_MUTANTS['LexDialogLifecycle'] = {
    'ClockEscapesBound',
    'IgnoreDenial',
    'AliasToMissingVersion',
    'DeleteVersionInUse',
    'ReportFulfilled',
    'ElicitOutOfOrder',
    'CloseEarly',
    'NoFallbackAfterRetries',
    'VersionFromUnbuiltLocale',
    'BuildWhileBuilding',
    'RecognizeWithoutAlias',
    'DeleteExpiredSession',
}
REQUIRED_SOURCE_SCOPES['LexDialogLifecycle'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/lex_models.go',
    'internal/aws/catalog/lex_runtime.go',
    'internal/aws/catalog/lex_test.go',
    'internal/aws/catalog/models/lexv2-models.json',
    'internal/aws/catalog/models/lexv2-runtime.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/services_ml.go',
    'internal/server/web/app.js',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/lexv2-models.json',
    'test/e2e/catalog_fixtures/lexv2-runtime.json',
    'test/e2e/lex_conversation.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/lex-conversation.jsx',
    'tools/console/src/lex-conversation.mjs',
    'tools/console/test/lex-conversation.test.mjs',
}
BASE_MODELS.add('IoTWirelessUplinkRouting')
BASE_INVARIANTS['IoTWirelessUplinkRouting'] = {
    'TypeOK',
    'LiveReferences',
    'UplinkOwnedByDevice',
    'RoutedToBinding',
    'RefusalFrame',
    'AuthorizedChange',
    'PeerIsolation',
}
REQUIRED_MUTANTS['IoTWirelessUplinkRouting'] = {
    'DeleteDestinationInUse',
    'CreateWithMissingDestination',
    'KeepUplinkOfDeletedDevice',
    'RouteToAnotherDestination',
    'ApplyRefusedRequest',
    'AcceptImplicitDeny',
    'WriteAcrossRegions',
}
REQUIRED_SOURCE_SCOPES['IoTWirelessUplinkRouting'] = {
    'internal/aws/catalog/iot_rules.go',
    'internal/aws/catalog/iotwireless.go',
    'internal/aws/catalog/iotwireless_test.go',
    'internal/aws/catalog/models/iotwireless.json',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/iotwireless.json',
    'test/e2e/iotwireless_uplink.py',
    'tools/console/src/iotwireless-devices.jsx',
    'tools/console/src/iotwireless-devices.mjs',
    'tools/console/test/iotwireless-devices.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}
BASE_MODELS.add('DeviceFarmDevicePools')
BASE_INVARIANTS['DeviceFarmDevicePools'] = {
    'TypeOK',
    'PoolsHaveLiveProject',
    'PoolLimit',
    'DeniedChangesNothing',
    'OtherRegionChangesNothing',
    'BothMaxMembersChangeNothing',
    'RemovedPoolHasNoCap',
}
REQUIRED_MUTANTS['DeviceFarmDevicePools'] = {
    'KeepPoolsOfDeletedProject',
    'CreatePoolWithoutLiveProject',
    'SkipPoolLimit',
    'IgnoreDenial',
    'IgnoreOtherRegion',
    'AcceptBothMaxMembers',
    'KeepCapOfDeletedPool',
}
REQUIRED_SOURCE_SCOPES['DeviceFarmDevicePools'] = {
    'internal/aws/catalog/devicefarm_pool.go',
    'internal/aws/catalog/devicefarm_pool_test.go',
    'internal/aws/catalog/devicefarm_runs.go',
    'internal/aws/catalog/devicefarm_runs_test.go',
    'internal/aws/catalog/devicefarm_uploads.go',
    'internal/aws/catalog/models/devicefarm.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_network.go',
    'internal/aws/catalog/services_network_test.go',
    'internal/aws/catalog/engine.go',
    'test/e2e/catalog_fixtures/devicefarm.json',
    'test/e2e/devicefarm_pools.py',
    'test/e2e/aws_catalog.py',
}
BASE_MODELS.add('A2IHumanLoops')
BASE_INVARIANTS['A2IHumanLoops'] = {
    'TypeOK',
    'RefusedFrame',
    'AuthorizedChange',
    'IdempotentStart',
    'StartNeedsFlow',
    'CompletedHasOutput',
    'OutputOnlyWhenCompleted',
    'CompleteFromInProgress',
    'DeleteNotInProgress',
    'StopOnlyInProgress',
    'QuotaRespected',
    'RegionIsolation',
}
REQUIRED_MUTANTS['A2IHumanLoops'] = {
    'StoreUnknownStatus',
    'StoreRefusedStart',
    'SkipStartAuthorization',
    'RestartOnReplay',
    'SkipFlowCheck',
    'CompleteWithoutOutput',
    'ReuseGenerationOnRestart',
    'CompleteAnyState',
    'IgnoreTaskCount',
    'DeleteInProgress',
    'StopCompleted',
    'RestopStopped',
    'SkipQuota',
    'DescribeAcrossRegions',
}
REQUIRED_SOURCE_SCOPES['A2IHumanLoops'] = {
    'internal/aws/catalog/a2i_human_loops.go',
    'internal/aws/catalog/a2i_human_loops_test.go',
    'internal/aws/catalog/models/sagemaker-a2i-runtime.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/a2i_output.go',
    'internal/aws/a2i_output_test.go',
    'internal/server/a2i_completion.go',
    'internal/server/a2i_completion_test.go',
    'internal/server/operator_control.go',
    'test/e2e/catalog_fixtures/sagemaker-a2i-runtime.json',
    'test/e2e/a2i_human_loops.py',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_ml.go',
    'internal/server/server.go',
    'tools/console/src/a2i-human-loops.jsx',
    'tools/console/src/a2i-human-loops.mjs',
    'tools/console/test/a2i-human-loops.test.mjs',
    'tools/console/src/aws-navigation-coverage.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# Redshift Data API statements: availability, authorization, refusal frame, results, ownership and client tokens.
BASE_MODELS.add('RedshiftDataStatements')
BASE_INVARIANTS['RedshiftDataStatements'] = {
    'TypeOK',
    'AvailableOnly',
    'AuthorizedOnly',
    'SupportedOnly',
    'RefusedFrame',
    'ResultFaithful',
    'OwnerScopedRead',
    'TokenOnce',
}
REQUIRED_MUTANTS['RedshiftDataStatements'] = {
    'RunOnUnavailableCluster',
    'IgnoreDeny',
    'StoreUnsupportedSQL',
    'RefusalDropsStatements',
    'CancelAborts',
    'ConstantResult',
    'FinishOnUnknownDatabase',
    'ReadOtherCallersStatement',
    'ReadAcrossRegions',
    'ReadExpiredStatement',
    'ReplayRunsAgain',
}
REQUIRED_SOURCE_SCOPES['RedshiftDataStatements'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/redshift-data.json',
    'internal/aws/catalog/redshift_data.go',
    'internal/aws/catalog/redshift_data_test.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/services_data2.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/redshift-data.json',
    'test/e2e/catalog_fixtures/redshift.json',
    'test/e2e/redshift_data_statements.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/redshift-data.jsx',
    'tools/console/src/redshift-data.mjs',
    'tools/console/test/redshift-data.test.mjs',
}


# Amazon EKS clusters, managed node groups and access entries: lifecycle, guards, cascades, authorization and Region isolation.
BASE_MODELS.add('EKSClusterLifecycle')
BASE_INVARIANTS['EKSClusterLifecycle'] = {
    'TypeOK',
    'NodegroupNeedsActiveCluster',
    'EntriesNeedAPIModeCluster',
    'NoOrphanAssociation',
    'AuthorizedWrites',
    'RegionIsolation',
}
REQUIRED_MUTANTS['EKSClusterLifecycle'] = {
    'SkipCreateClusterAuthorization',
    'SkipCreateNodegroupAuthorization',
    'SkipCreateAccessEntryAuthorization',
    'NodegroupOnCreatingCluster',
    'DeleteClusterWithNodegroups',
    'AccessEntryInConfigMapMode',
    'KeepAccessEntriesOfDeletedCluster',
    'KeepAssociationsOfDeletedEntry',
    'AssociateWithoutEntry',
    'CreateClusterInEveryRegion',
}
REQUIRED_SOURCE_SCOPES['EKSClusterLifecycle'] = {
    'internal/aws/catalog/eks.go',
    'internal/aws/catalog/eks_cluster.go',
    'internal/aws/catalog/eks_nodegroup.go',
    'internal/aws/catalog/eks_access.go',
    'internal/aws/catalog/eks_test.go',
    'internal/aws/catalog/eks_nodegroup_test.go',
    'internal/aws/catalog/eks_access_test.go',
    'internal/aws/catalog/eks_fargate.go',
    'internal/aws/catalog/eks_kubernetes.go',
    'internal/aws/catalog/eks_pods.go',
    'internal/aws/eks_token.go',
    'internal/aws/catalog/eks_fargate_test.go',
    'internal/aws/catalog/eks_pods_test.go',
    'internal/server/eks_kubernetes_test.go',
    'test/e2e/eks_pods.py',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/catalog/services_compute_test.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/models/eks.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'test/e2e/catalog_fixtures/eks.json',
    'test/e2e/eks_lifecycle.py',
    'tools/console/src/eks-clusters.jsx',
    'tools/console/src/eks-clusters.mjs',
    'tools/console/test/eks-clusters.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/EKSClusterLifecycle.tla',
    'formal/EKSClusterLifecycle.cfg',
}
BASE_MODELS.add('GameLiftAnywhereHosting')
BASE_INVARIANTS['GameLiftAnywhereHosting'] = {
    'TypeOK',
    'NoOrphanComputes',
    'FleetQuota',
    'ComputeQuota',
    'ReadableBuildsOnly',
    'DeniedChangesNothing',
    'RegionIsolation',
}
REQUIRED_MUTANTS['GameLiftAnywhereHosting'] = {
    'SkipFleetQuota',
    'SkipComputeQuota',
    'KeepComputesOfDeletedFleet',
    'RegisterWithoutFleet',
    'StoreUnreadableBuild',
    'SkipCreateFleetAuthorization',
    'SkipRegisterAuthorization',
    'SkipDeregisterAuthorization',
    'SkipDeleteFleetAuthorization',
    'SkipCreateBuildAuthorization',
    'SkipDeleteBuildAuthorization',
    'CreateFleetInEveryRegion',
}
REQUIRED_SOURCE_SCOPES['GameLiftAnywhereHosting'] = {
    'internal/aws/catalog/gamelift_hosting.go',
    'internal/aws/catalog/gamelift_fleets.go',
    'internal/aws/catalog/gamelift_sessions.go',
    'internal/aws/catalog/gamelift_search.go',
    'internal/aws/catalog/gamelift_processes.go',
    'internal/aws/catalog/gamelift_hosting_test.go',
    'internal/aws/catalog/gamelift_sessions_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/models/gamelift.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/gamelift_s3.go',
    'internal/aws/gamelift_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/gamelift.json',
    'test/e2e/gamelift_hosting.py',
    'test/e2e/aws_catalog_fixtures.py',
    'tools/console/src/gamelift-hosting.jsx',
    'tools/console/src/gamelift-hosting.mjs',
    'tools/console/test/gamelift-hosting.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# Amazon Aurora clusters, snapshots and the RDS Data API local SQL subset.
BASE_MODELS.add('AuroraClusterData')
BASE_INVARIANTS['AuroraClusterData'] = {
    'TypeOK',
    'AuthorizationGate',
    'RefusalFrame',
    'PeerFrame',
    'DataGate',
    'DeleteGate',
    'DataWithCluster',
    'SnapshotGate',
    'LegacyStays',
    'InstanceBound',
}
REQUIRED_MUTANTS['AuroraClusterData'] = {
    'IgnoreDenial',
    'CommitRefusedRequest',
    'WriteEveryRegion',
    'SkipHttpEndpoint',
    'SkipWriterReady',
    'DeleteWithInstances',
    'KeepDataOnDelete',
    'SnapshotCreatingCluster',
    'PromoteEarlierRecord',
    'IgnoreInstanceQuota',
    'UndocumentedStatus',
}
REQUIRED_SOURCE_SCOPES['AuroraClusterData'] = {
    'internal/aws/catalog/aurora_lifecycle.go',
    'internal/aws/catalog/aurora_data.go',
    'internal/aws/catalog/aurora_sql.go',
    'internal/aws/catalog/aurora_snapshot.go',
    'internal/aws/catalog/aurora_snapshot_test.go',
    'internal/aws/catalog/aurora_test.go',
    'internal/aws/aurora_data_secret.go',
    'internal/aws/aurora_data_secret_test.go',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/rds.json',
    'internal/aws/catalog/models/rds-data.json',
    'internal/aws/catalog/rds_instance_groups_test.go',
    'internal/aws/catalog/services_records_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/rds.json',
    'test/e2e/catalog_fixtures/rds-data.json',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/aurora_data_api.py',
    'tools/console/src/aurora.jsx',
    'tools/console/src/aurora.mjs',
    'tools/console/test/aurora.test.mjs',
    'tools/console/src/catalog.jsx',
    'formal/AuroraClusterData.tla',
    'formal/AuroraClusterData.cfg',
}

# Amazon WorkSpaces directories and WorkSpaces: quota, deregistration, AutoStop actions, denials, termination and Region isolation.
BASE_MODELS.add('WorkSpacesLifecycle')
BASE_INVARIANTS['WorkSpacesLifecycle'] = {
    'TypeOK',
    'QuotaRespected',
    'NoOrphans',
    'AutoStopOnly',
    'DeniedChangesNothing',
    'TerminatedIsFinal',
    'RegionIsolation',
}
REQUIRED_MUTANTS['WorkSpacesLifecycle'] = {
    'SkipWorkSpacesQuota',
    'DeregisterWithLiveWorkSpaces',
    'StopAlwaysOnWorkSpace',
    'AcceptImplicitDeny',
    'IgnoreExplicitDeny',
    'RestartTerminatedWorkSpace',
    'UseDirectoryAcrossRegions',
}
REQUIRED_SOURCE_SCOPES['WorkSpacesLifecycle'] = {
    'internal/aws/catalog/workspaces_native.go',
    'internal/aws/catalog/workspaces_directory.go',
    'internal/aws/catalog/workspaces_bundle.go',
    'internal/aws/catalog/workspaces_lifecycle.go',
    'internal/aws/catalog/workspaces_native_test.go',
    'internal/aws/workspaces_references.go',
    'internal/aws/workspaces_references_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/models/workspaces.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/workspaces.json',
    'test/e2e/workspaces_lifecycle.py',
    'tools/console/src/workspaces-native.jsx',
    'tools/console/src/workspaces-native.mjs',
    'tools/console/test/workspaces-native.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/aws/catalog/openapi_test.go',
}


# Telco Network Builder packages: onboarding, usage, enablement and network instance rules.
BASE_MODELS.add('TNBPackageOnboarding')
BASE_INVARIANTS['TNBPackageOnboarding'] = {
    'TypeOK',
    'EnabledOnboarded',
    'UniqueVNFD',
    'RefsResolved',
    'FunctionUsage',
    'NetworkUsage',
    'InstanceTarget',
    'InstanceQuota',
    'DeletedClean',
}
REQUIRED_MUTANTS['TNBPackageOnboarding'] = {
    'EnableCreatedPackage',
    'ShareVNFDAcrossPackages',
    'OnboardUnresolvedNSD',
    'DeleteFunctionInUse',
    'KeepFunctionUsageAfterNetworkDelete',
    'SkipFunctionUsageOnOnboard',
    'NetworkUnusedAfterAnyInstanceDelete',
    'DeleteNetworkWithInstances',
    'InstanceFromCreatedPackage',
    'IgnoreInstanceQuota',
    'DeleteKeepsDescriptor',
}
REQUIRED_SOURCE_SCOPES['TNBPackageOnboarding'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/tnb.json',
    'internal/aws/catalog/protocol.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_ops.go',
    'internal/aws/catalog/services_ops_test.go',
    'internal/aws/catalog/tnb.go',
    'internal/aws/catalog/tnb_test.go',
    'internal/server/web/app.js',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/tnb.json',
    'test/e2e/tnb_packages.py',
    'test/e2e/tnb_packages_console.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/tnb-packages.jsx',
    'tools/console/src/tnb-packages.mjs',
    'tools/console/test/tnb-packages.test.mjs',
}
BASE_MODELS.add('WorkMailMailboxes')
BASE_INVARIANTS['WorkMailMailboxes'] = {
    'TypeOK',
    'UniqueAddress',
    'EnabledHasDomainAddress',
    'DeleteOnlyDisabled',
    'RefusedFrame',
    'UsersNeedActiveOrganization',
    'DescribeAfterAuthorization',
    'DescribeMatchesState',
}
REQUIRED_MUTANTS['WorkMailMailboxes'] = {
    'RegisterForeignAddress',
    'RegisterUsedAddress',
    'DeregisterKeepsAddress',
    'DeleteEnabledUser',
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'UsersInCreatingOrganization',
    'DeleteOrganizationKeepsUsers',
    'DescribeBeforeAuthorization',
    'DescribeReportsMissingUser',
}
REQUIRED_SOURCE_SCOPES['WorkMailMailboxes'] = {
    'internal/aws/catalog/workmail_users.go',
    'internal/aws/catalog/workmail_users_test.go',
    'internal/aws/catalog/services_business.go',
    'internal/aws/catalog/services_business_test.go',
    'internal/aws/catalog/models/workmail.json',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/workmail.json',
    'test/e2e/workmail_mailboxes.py',
    'test/e2e/workmail_console.py',
    'tools/console/src/workmail-users.jsx',
    'tools/console/src/workmail-users.mjs',
    'tools/console/test/workmail-users.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('BeanstalkConfigurationTemplates')
BASE_INVARIANTS['BeanstalkConfigurationTemplates'] = {
    'TypeOK',
    'TemplateLimit',
    'OnlyValidTemplates',
    'RefusedFrame',
    'OnlyLegitimateChanges',
    'SettingsKeptAfterCreation',
    'RegionIsolation',
}
REQUIRED_MUTANTS['BeanstalkConfigurationTemplates'] = {
    'SkipTemplateLimit',
    'CopySkipsTemplateLimit',
    'StoreInvalidTemplate',
    'RefusedRequestWrites',
    'AcceptWithoutPermission',
    'ApplyFailedConfigurationUpdate',
    'TemplateDeleteResetsEnvironment',
    'TemplateUpdateReachesEnvironment',
    'CreateIgnoresTemplate',
    'TouchPeerRegion',
}
REQUIRED_SOURCE_SCOPES['BeanstalkConfigurationTemplates'] = {
    'internal/aws/catalog/beanstalk_config.go',
    'internal/aws/catalog/beanstalk_config_test.go',
    'internal/aws/catalog/beanstalk_environments.go',
    'internal/aws/catalog/beanstalk_environments_test.go',
    'internal/aws/catalog/services_compute2.go',
    'internal/aws/catalog/services_compute2_test.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/elasticbeanstalk.json',
    'internal/aws/catalog/semantics.go',
    'test/e2e/catalog_fixtures/elasticbeanstalk.json',
    'test/e2e/beanstalk_environments.py',
    'tools/console/src/beanstalk-environments.jsx',
    'tools/console/src/beanstalk-environments.mjs',
    'tools/console/test/beanstalk-environments.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/BeanstalkConfigurationTemplates.tla',
    'formal/BeanstalkConfigurationTemplates.cfg',
    'test/e2e/beanstalk_config_teams.py',
    'test/e2e/beanstalk_config_browser.cjs',
}


# AWS Network Firewall firewalls: policy integrity, quota, protections, refusal frames and Region isolation.
BASE_MODELS.add('NetworkFirewallFirewalls')
BASE_INVARIANTS['NetworkFirewallFirewalls'] = {
    'TypeOK',
    'PolicyIntegrity',
    'QuotaBound',
    'FailedRequestFrame',
    'DeleteProtection',
    'PolicyChangeProtection',
    'SubnetChangeProtection',
    'CreateDefaultsProtected',
    'AssociationCount',
    'PeerFrame',
}
REQUIRED_MUTANTS['NetworkFirewallFirewalls'] = {
    'TypeOKOutOfRange',
    'DeleteUsedPolicy',
    'CreateWithoutPolicy',
    'IgnoreQuota',
    'IgnoreDenial',
    'IgnoreStaleToken',
    'ResolveForeignArn',
    'ForeignArnReachesPeer',
    'DeleteProtectedFirewall',
    'ChangeProtectedPolicy',
    'ChangeProtectedSubnets',
    'CreateUnprotected',
    'StoredAssociationCount',
}
REQUIRED_SOURCE_SCOPES['NetworkFirewallFirewalls'] = {
    'internal/aws/catalog/network_firewall.go',
    'internal/aws/catalog/network_firewall_endpoints.go',
    'internal/aws/catalog/network_firewall_evaluate.go',
    'internal/aws/catalog/network_firewall_evaluate_test.go',
    'internal/aws/catalog/network_firewall_logging.go',
    'internal/aws/catalog/network_firewall_rules.go',
    'internal/aws/catalog/network_firewall_test.go',
    'internal/aws/catalog/network_firewall_traffic.go',
    'internal/aws/catalog/services_engine2.go',
    'internal/aws/catalog/services_engine2_test.go',
    'internal/aws/catalog/models/network-firewall.json',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/network-firewall.json',
    'test/e2e/network_firewall_firewalls.py',
    'formal/NetworkFirewallFirewalls.tla',
    'formal/NetworkFirewallFirewalls.cfg',
}

# AWS Transform MGN inventory imports: live application membership, the
# per-application quota, archive only after disconnect, never launchable,
# unique user-provided IDs and refused rows that write nothing.
BASE_MODELS.add('MGNInventory')
BASE_INVARIANTS['MGNInventory'] = {
    'TypeOK',
    'MembershipLive',
    'ApplicationQuota',
    'ArchivedDisconnected',
    'NeverLaunchable',
    'UniqueNames',
    'ServersNamed',
    'RefusedFrame',
}
REQUIRED_MUTANTS['MGNInventory'] = {
    'IgnoreApplicationQuota',
    'DeleteApplicationWithServers',
    'ArchivePendingServer',
    'RefusalWrites',
    'DuplicateUserProvidedID',
    'LaunchUnreplicatedServer',
    'UnnamedImportedServer',
    'UndocumentedDisconnectState',
}
REQUIRED_SOURCE_SCOPES['MGNInventory'] = {
    'internal/aws/catalog/mgn_servers.go',
    'internal/aws/catalog/mgn_import.go',
    'internal/aws/catalog/mgn_servers_test.go',
    'internal/aws/catalog/services_migration.go',
    'internal/aws/catalog/services_migration_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/source_servers.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/mgn.json',
    'test/e2e/catalog_fixtures/mgn.json',
    'test/e2e/mgn_import.py',
    'tools/console/src/mgn.jsx',
    'tools/console/src/mgn.mjs',
    'tools/console/test/mgn.test.mjs',
    'formal/MGNInventory.tla',
    'formal/MGNInventory.cfg',
}


# ECS tasks that the simulator cannot run and services: TaskFailedToStart lifecycle, desiredCount 0, refusal frame and cluster deletion guard.
BASE_MODELS.add('ECSTaskServiceLifecycle')
BASE_INVARIANTS['ECSTaskServiceLifecycle'] = {
    'TypeOK',
    'NeverRuns',
    'StoppedHasCode',
    'ProvisioningWindow',
    'UserStopBeforeFailure',
    'UserStopDropsTags',
    'DesiredZero',
    'RefusalChangesNothing',
    'DeleteOnlyWhenIdle',
    'PurgeOnlyExpired',
}
REQUIRED_MUTANTS['ECSTaskServiceLifecycle'] = {
    'ClockPastBound',
    'StartContainerWithoutRuntime',
    'StopFailedTaskWithoutCode',
    'ProvisionPastWindow',
    'UserStopAfterFailure',
    'KeepTagsOnUserStop',
    'AcceptDesiredCount',
    'RunDespiteDeny',
    'RunInvalidInput',
    'StopDespiteDeny',
    'CreateServiceDespiteDeny',
    'DeleteLiveCluster',
    'PurgeRetainedTask',
}
REQUIRED_SOURCE_SCOPES['ECSTaskServiceLifecycle'] = {
    'internal/aws/catalog/ecs_workload.go',
    'internal/aws/catalog/ecs_tasks.go',
    'internal/aws/catalog/ecs_services.go',
    'internal/aws/catalog/ecs_workload_test.go',
    'internal/aws/catalog/ecs_workload_boundaries_test.go',
    'internal/aws/catalog/ecs_revisions_test.go',
    'internal/aws/catalog/openapi_test.go',
    'internal/aws/catalog/services_compute.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/ecs.json',
    'test/e2e/catalog_fixtures/ecs.json',
    'test/e2e/ecs_tasks_services.py',
    'tools/console/src/ecs-workloads.jsx',
    'tools/console/src/ecs-workloads.mjs',
    'tools/console/test/ecs-workloads.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'internal/aws/catalog/ecs_workload_refusals_test.go',
    'internal/aws/catalog/ecs_workload_faults_test.go',
    'internal/aws/catalog/ecs_worker.go',
    'internal/aws/catalog/ecs_worker_test.go',
}


# AWS IoT Core certificates, policy attachments and thing principals.
BASE_MODELS.add('IoTCertificateAttachments')
BASE_INVARIANTS['IoTCertificateAttachments'] = {
    'TypeOK',
    'RefusedChangesNothing',
    'AttachmentsAreLive',
    'RegionIsolation',
    'PolicyLimit',
    'ExclusiveThing',
    'RevokedIsFinal',
    'NoBusyDeletion',
}
REQUIRED_MUTANTS['IoTCertificateAttachments'] = {
    'DetachPolicyAddsUnknownCertificate',
    'GrantImplicitDeny',
    'GrantExplicitDeny',
    'DeletePolicyInUse',
    'DeleteThingWithPrincipals',
    'ForceDeleteKeepsPolicies',
    'AttachPolicyToForeignCertificate',
    'AttachForeignPrincipal',
    'SkipPolicyQuota',
    'ShareExclusiveCertificate',
    'ReactivateRevokedCertificate',
    'DeleteActiveCertificate',
    'DeleteCertificateAttachedToThing',
}
REQUIRED_SOURCE_SCOPES['IoTCertificateAttachments'] = {
    'internal/aws/catalog/iot_rules.go',
    'internal/aws/catalog/iot_rule_sql.go',
    'internal/aws/catalog/iot_rules_test.go',
    'internal/aws/catalog/iot_rule_sql_test.go',
    'internal/aws/iot_rule_actions.go',
    'test/e2e/iot_topic_rules.py',
    'internal/aws/catalog/iot_defender.go',
    'internal/aws/catalog/iot_defender_detect.go',
    'internal/aws/catalog/iot_data.go',
    'internal/aws/catalog/iot_defender_test.go',
    'internal/aws/catalog/iot_mqtt.go',
    'internal/aws/catalog/models/iot-data.json',
    'internal/server/iot_mqtt_test.go',
    'test/e2e/catalog_fixtures/iot-data.json',
    'internal/server/operator_control.go',
    'internal/aws/catalog/iot_certificates.go',
    'internal/aws/catalog/iot_certificates_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/iot.json',
    'test/e2e/catalog_fixtures/iot.json',
    'test/e2e/iot_certificates.py',
    'tools/console/src/iot-certificates.jsx',
    'tools/console/src/iot-certificates.mjs',
    'tools/console/test/iot-certificates.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# WorkSpaces Applications: no streaming, live associations, refusals and Region isolation.
BASE_MODELS.add('AppStreamProvisioning')
BASE_INVARIANTS['AppStreamProvisioning'] = {
    'TypeOK',
    'NoStreaming',
    'FleetStackHasBoth',
    'UserStackHasBoth',
    'RefusedChangesNothing',
    'RegionIsolation',
}
REQUIRED_MUTANTS['AppStreamProvisioning'] = {
    'StartFleetServed',
    'DeleteAssociatedFleet',
    'DeleteAssociatedStack',
    'KeepAssignmentsOfDeletedStack',
    'KeepAssignmentsOfDeletedUser',
    'AssignMissingUser',
    'CreateFleetWithoutPassRole',
    'CreateFleetWithImage',
    'AssociateWithoutAuthorization',
    'CreateUserSendingEmail',
    'AssignWithoutAuthorization',
    'CreateStackInOtherRegion',
}
REQUIRED_SOURCE_SCOPES['AppStreamProvisioning'] = {
    'internal/aws/catalog/appstream_fleet.go',
    'internal/aws/catalog/appstream_users.go',
    'internal/aws/catalog/appstream_fleet_test.go',
    'internal/aws/catalog/appstream_users_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/models/appstream.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'test/e2e/catalog_fixtures/appstream.json',
    'test/e2e/appstream_fleets.py',
}
BASE_MODELS.add('SecureBrowserAssociations')
BASE_INVARIANTS['SecureBrowserAssociations'] = {
    'TypeOK',
    'FailedWriteFrame',
    'RegionFrame',
    'NoReplacement',
    'SettingsInUseKept',
    'DeleteReleases',
    'SameRegion',
    'BothSidesAgree',
}
REQUIRED_MUTANTS['SecureBrowserAssociations'] = {
    'CommitDeniedAssociation',
    'CommitFailedDisassociation',
    'DisassociateOtherRegion',
    'ReplaceSettings',
    'DeleteSettingsInUse',
    'DeletePortalKeepsSettings',
    'AssociateAcrossRegions',
    'OneSidedAssociation',
    'OneSidedDisassociation',
}
REQUIRED_SOURCE_SCOPES['SecureBrowserAssociations'] = {
    'formal/SecureBrowserAssociations.tla',
    'formal/SecureBrowserAssociations.cfg',
    'internal/aws/catalog/secure_browser.go',
    'internal/aws/catalog/secure_browser_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/services_edge_test.go',
    'internal/aws/catalog/models/workspaces-web.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/secure_browser_network.go',
    'internal/aws/secure_browser_network_test.go',
    'test/e2e/catalog_fixtures/workspaces-web.json',
    'test/e2e/workspaces_secure_browser.py',
    'tools/console/src/secure-browser.jsx',
    'tools/console/src/secure-browser.mjs',
    'tools/console/test/secure-browser.test.mjs',
    'tools/console/test/secure-browser-panel.test.mjs',
}


# Amazon Q Business native indexes: whole-batch ingestion, limit, cascade, Region isolation and source-backed search.
BASE_MODELS.add('QBusinessDocumentIndex')
BASE_INVARIANTS['QBusinessDocumentIndex'] = {
    'TypeOK',
    'RegionIsolation',
    'WithinLimit',
    'CascadeDelete',
    'RefusedBatchFrame',
    'WholeBatch',
    'RemovedBatch',
    'SourceBacked',
}
REQUIRED_MUTANTS['QBusinessDocumentIndex'] = {
    'StoreUntypedText',
    'PutWritesEveryRegion',
    'PutPastLimit',
    'PutIntoDroppedIndex',
    'DropKeepsDocuments',
    'PutIgnoresDeny',
    'PutStoresInvalidBatch',
    'DeleteIgnoresDeny',
    'PartialBatch',
    'DeleteKeepsDocument',
    'SearchOtherRegion',
    'SearchDropsDocument',
}
REQUIRED_SOURCE_SCOPES['QBusinessDocumentIndex'] = {
    'internal/aws/catalog/qbusiness_documents.go',
    'internal/aws/catalog/qbusiness_search.go',
    'internal/aws/catalog/qbusiness_chat.go',
    'internal/aws/catalog/qbusiness_chat_test.go',
    'internal/aws/catalog/qbusiness_sources.go',
    'internal/aws/catalog/qbusiness_sources_test.go',
    'internal/aws/catalog/qbusiness_test.go',
    'internal/aws/catalog/services_business.go',
    'internal/aws/catalog/services_business_test.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/qbusiness.json',
    'test/e2e/catalog_fixtures/qbusiness.json',
    'test/e2e/qbusiness_chat.py',
    'test/e2e/qbusiness_retrieval.py',
    'formal/QBusinessDocumentIndex.tla',
    'formal/QBusinessDocumentIndex.cfg',
    'tools/console/src/qbusiness-documents.jsx',
    'tools/console/src/qbusiness-documents.mjs',
    'tools/console/test/qbusiness-documents.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}
BASE_MODELS.add('OdbClusterLifecycle')
BASE_INVARIANTS['OdbClusterLifecycle'] = {
    'TypeOK',
    'ClustersHaveLiveParents',
    'NeverProvisioned',
    'SameZone',
    'HostUnique',
    'TokenOnce',
    'ClusterLimit',
    'DeniedChangesNothing',
}
REQUIRED_MUTANTS['OdbClusterLifecycle'] = {
    'DeleteNetworkInUse',
    'DeleteInfraInUse',
    'CreateWithoutInfra',
    'ReportAvailable',
    'IgnoreZone',
    'ReuseHostname',
    'IgnoreTokenReplay',
    'SkipClusterLimit',
    'DeleteWhenDenied',
}
REQUIRED_SOURCE_SCOPES['OdbClusterLifecycle'] = {
    'internal/aws/catalog/odb.go',
    'internal/aws/catalog/odb_test.go',
    'internal/aws/catalog/models/odb.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_data.go',
    'internal/aws/catalog/services_data_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/openapi_test.go',
    'test/e2e/catalog_fixtures/odb.json',
    'test/e2e/odb_clusters.py',
}


# AWS IoT Greengrass V2 deployments: one active revision per target, cancel before delete, stored versions only.
BASE_MODELS.add('GreengrassDeployments')
BASE_INVARIANTS['GreengrassDeployments'] = {
    'TypeOK',
    'OneActivePerTarget',
    'ActiveIsLatest',
    'RevisionsUnique',
    'RefusedWriteFrame',
    'DeleteOnlyCanceled',
    'CancelOnlyActive',
    'DeployedVersionStored',
}
REQUIRED_MUTANTS['GreengrassDeployments'] = {
    'KeepPreviousActiveRevision',
    'ReuseRevisionNumber',
    'CountRevisionsFromLiveRows',
    'IgnoreCreateDeny',
    'SkipTargetCheck',
    'IgnoreVersionDeleteDeny',
    'DeployUnstoredVersion',
    'DeleteActiveDeployment',
    'CancelCanceledDeployment',
    'UnknownCanceledStatus',
}
REQUIRED_SOURCE_SCOPES['GreengrassDeployments'] = {
    'internal/aws/catalog/greengrass_core.go',
    'internal/aws/catalog/greengrass_core_test.go',
    'internal/server/operator_control.go',
    'internal/aws/catalog/greengrass.go',
    'internal/aws/catalog/greengrass_components.go',
    'internal/aws/catalog/greengrass_deployments.go',
    'internal/aws/catalog/greengrass_test.go',
    'internal/aws/catalog/greengrass_deployments_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/greengrassv2.json',
    'test/e2e/catalog_fixtures/greengrassv2.json',
    'test/e2e/greengrass_deployments.py',
    'tools/console/src/greengrass-v2.jsx',
    'tools/console/src/greengrass-v2.mjs',
    'tools/console/test/greengrass-v2.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/GreengrassDeployments.tla',
    'formal/GreengrassDeployments.cfg',
}


# Amazon GameLift Streams stream groups and application associations: both-sided links, defaults, READY-only, refusal frames, authorization, age and Region isolation.
BASE_MODELS.add('GameLiftStreamsAssociations')
BASE_INVARIANTS['GameLiftStreamsAssociations'] = {
    'TypeOK',
    'BothSides',
    'DefaultAssociated',
    'AssociatedExist',
    'AssociatedReady',
    'PrimaryKept',
    'NoGroupNoLinks',
    'RefusedFrame',
    'AuthorizedChange',
    'NoLateAssociation',
    'RegionIsolation',
}
REQUIRED_MUTANTS['GameLiftStreamsAssociations'] = {
    'UnknownLocation',
    'OneSidedAssociate',
    'KeepRemovedDefault',
    'NoDefaultOnFirst',
    'DeleteLinkedApplication',
    'AssociateErrorApplication',
    'RemovePrimary',
    'KeepLinksOnGroupDelete',
    'WriteOnRefusal',
    'IgnoreGroupDenial',
    'IgnoreApplicationDenial',
    'IgnoreDefaultAssociateDenial',
    'AssociateOldGroup',
    'WritePeerRegion',
}
REQUIRED_SOURCE_SCOPES['GameLiftStreamsAssociations'] = {
    'internal/aws/catalog/gameliftstreams.go',
    'internal/aws/catalog/gameliftstreams_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/services_edge_test.go',
    'internal/aws/catalog/models/gameliftstreams.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/gameliftstreams_s3.go',
    'internal/aws/gameliftstreams_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/gameliftstreams.json',
    'test/e2e/gameliftstreams_control.py',
    'tools/console/src/gameliftstreams-groups.jsx',
    'tools/console/src/gameliftstreams-groups.mjs',
    'tools/console/test/gameliftstreams-groups.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# AWS Elemental MediaConnect flows, sources and outputs.
BASE_MODELS.add('MediaConnectFlows')
BASE_INVARIANTS['MediaConnectFlows'] = {
    'TypeOK',
    'RefusedChangesNothing',
    'NeverStarted',
    'NeverActive',
    'OnlyStoppedFlowsAreDeleted',
    'ChildrenHaveLiveFlow',
    'SourceBounds',
    'OutputLimit',
    'FlowQuota',
    'PrimaryIsSource',
    'RegionIsolation',
}
REQUIRED_MUTANTS['MediaConnectFlows'] = {
    'RemoveOutputLosesOwner',
    'GrantImplicitDeny',
    'GrantExplicitDeny',
    'CreateFlowSkipsDependentActions',
    'DeleteFlowSkipsDependentActions',
    'StartFlowClaimsActive',
    'DeleteStartedFlow',
    'StopFlowKeepsError',
    'DeleteFlowKeepsChildren',
    'RemoveLastSource',
    'SkipSourceQuota',
    'SkipOutputQuota',
    'SkipFlowQuota',
    'RemovePrimarySource',
    'PrimaryFromAnotherFlow',
    'DeleteFlowKeepsPrimary',
    'AddOutputToPeerFlow',
}
REQUIRED_SOURCE_SCOPES['MediaConnectFlows'] = {
    'internal/aws/catalog/mediaconnect_flows.go',
    'internal/aws/catalog/mediaconnect_flows_test.go',
    'internal/aws/catalog/services_media2.go',
    'internal/aws/catalog/services_media2_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/mediaconnect.json',
    'test/e2e/catalog_fixtures/mediaconnect.json',
    'tools/console/src/mediaconnect-flows.jsx',
    'tools/console/src/mediaconnect-flows.mjs',
    'tools/console/test/mediaconnect-flows.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}
BASE_MODELS.add('MediaPackageOrigins')
BASE_INVARIANTS['MediaPackageOrigins'] = {
    'TypeOK',
    'NoOrphanEndpoints',
    'NoOrphanConfigurations',
    'EndpointQuota',
    'ConfigQuota',
    'NoDRMStored',
    'DeniedChangesNothing',
    'RegionIsolation',
}
REQUIRED_MUTANTS['MediaPackageOrigins'] = {
    'DeleteChannelWithEndpoints',
    'EndpointWithoutChannel',
    'DeleteGroupWithConfigs',
    'ConfigWithoutGroup',
    'SkipEndpointQuota',
    'SkipConfigQuota',
    'StoreEndpointDRM',
    'StoreConfigDRM',
    'SkipCreateChannelAuthorization',
    'SkipDeleteChannelAuthorization',
    'SkipCreateEndpointAuthorization',
    'SkipDeleteEndpointAuthorization',
    'SkipCreateGroupAuthorization',
    'SkipDeleteGroupAuthorization',
    'SkipCreateConfigAuthorization',
    'SkipDeleteConfigAuthorization',
    'CreateChannelInEveryRegion',
}
REQUIRED_SOURCE_SCOPES['MediaPackageOrigins'] = {
    'internal/aws/catalog/mediapackage_endpoints.go',
    'internal/aws/catalog/mediapackage_endpoints_test.go',
    'internal/aws/catalog/mediapackage_hls.go',
    'internal/aws/catalog/mediapackage_ingest.go',
    'internal/aws/catalog/mediapackage_delivery.go',
    'internal/aws/catalog/mediapackage_hls_test.go',
    'internal/server/mediapackage_hls_test.go',
    'internal/aws/catalog/services_media.go',
    'internal/aws/catalog/services_media_test.go',
    'internal/aws/catalog/models/mediapackage.json',
    'internal/aws/catalog/models/mediapackage-vod.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'test/e2e/catalog_fixtures/mediapackage.json',
    'test/e2e/catalog_fixtures/mediapackage-vod.json',
    'test/e2e/mediapackage_origins.py',
    'test/e2e/mediapackage_hls.py',
    'tools/console/src/mediapackage-origins.jsx',
    'tools/console/src/mediapackage-origins.mjs',
    'tools/console/test/mediapackage-origins.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

BASE_MODELS.add('WorkspacesInstancesLifecycle')
BASE_INVARIANTS['WorkspacesInstancesLifecycle'] = {
    'TypeOK',
    'Forward',
    'QuotaHolds',
    'AttachedToAllocated',
    'DeviceUnique',
    'DeletedDetached',
    'RefusedFrame',
}
REQUIRED_MUTANTS['WorkspacesInstancesLifecycle'] = {
    'CreateWhenDenied',
    'CreateDespiteTagDeny',
    'CreateAfterFailedCommit',
    'IgnoreLiveQuota',
    'IgnoreAllocatingQuota',
    'DeleteDeallocated',
    'KeepVolumesOnDelete',
    'AssociateToAllocating',
    'ShareDevice',
    'DeleteAssociatedVolume',
    'DisassociateWhenDenied',
    'DisassociateAnotherInstancesVolume',
}
REQUIRED_SOURCE_SCOPES['WorkspacesInstancesLifecycle'] = {
    'internal/aws/catalog/workspaces_instances.go',
    'internal/aws/catalog/workspaces_instances_test.go',
    'internal/aws/catalog/models/workspaces-instances.json',
    'test/e2e/catalog_fixtures/workspaces-instances.json',
    'test/e2e/workspaces_instances_workflow.py',
    'tools/console/src/workspaces-instances.jsx',
    'tools/console/src/workspaces-instances.mjs',
    'tools/console/test/workspaces-instances.test.mjs',
}


# IVS channels and stream keys: one key per channel, reference guard, refusal frame, authorized key deletion, never live.
BASE_MODELS.add('IVSChannelStreamKeys')
BASE_INVARIANTS['IVSChannelStreamKeys'] = {
    'TypeOK',
    'KeysBelongToChannels',
    'OneKeyPerChannel',
    'ReferencedRecordingExists',
    'RefusalChangesNothing',
    'OnlyAuthorizedKeysDeleted',
    'NeverLive',
}
REQUIRED_MUTANTS['IVSChannelStreamKeys'] = {
    'KeyForUnknownChannel',
    'KeepKeysOfDeletedChannel',
    'IgnoreKeyQuota',
    'DeleteReferencedRecording',
    'NameMissingRecording',
    'CreateChannelDespiteDeny',
    'CreateKeyDespiteDeny',
    'DeleteReplacedKey',
    'ReportLiveStream',
}
REQUIRED_SOURCE_SCOPES['IVSChannelStreamKeys'] = {
    'internal/aws/catalog/ivs_channels.go',
    'internal/aws/catalog/ivs_channels_test.go',
    'internal/aws/catalog/ivs_channels_faults_test.go',
    'internal/aws/catalog/ivs_playback_keys.go',
    'internal/aws/catalog/ivs_playback_keys_test.go',
    'internal/aws/catalog/services_media2.go',
    'internal/aws/catalog/services_media2_test.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/ivs.json',
    'test/e2e/catalog_fixtures/ivs.json',
    'test/e2e/ivs_channels.py',
    'tools/console/src/ivs-channels.jsx',
    'tools/console/src/ivs-channels.mjs',
    'tools/console/test/ivs-channels.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}



# AWS Elemental MediaLive pull inputs, channel input attachments and schedules.
BASE_MODELS.add('MediaLiveSchedule')
BASE_INVARIANTS['MediaLiveSchedule'] = {
    'TypeOK',
    'AuthorizationGate',
    'RefusalFrame',
    'SingleAttachment',
    'AttachmentsLocal',
    'ClassPairing',
    'FollowClosed',
    'SwitchTargetsAttached',
    'ScheduleWithChannel',
    'ActionBound',
    'PeerFrame',
}
REQUIRED_MUTANTS['MediaLiveSchedule'] = {
    'IgnoreDenial',
    'CommitRefusedRequest',
    'AttachToTwoChannels',
    'AttachAcrossRegions',
    'PairAnyClass',
    'DowngradeAttachedInput',
    'DeleteFollowedAction',
    'FollowMissingAction',
    'SwitchToMissingAttachment',
    'DropSwitchedAttachment',
    'KeepScheduleOnChannelDelete',
    'IgnoreActionLimit',
    'DeleteForeignInput',
    'UndocumentedChannelState',
}
REQUIRED_SOURCE_SCOPES['MediaLiveSchedule'] = {
    'internal/aws/catalog/medialive_inputs.go',
    'internal/aws/catalog/medialive_schedule.go',
    'internal/aws/catalog/medialive_audio.go',
    'internal/aws/catalog/medialive_hls.go',
    'internal/aws/catalog/medialive_plan.go',
    'internal/aws/catalog/medialive_run.go',
    'internal/aws/catalog/medialive_run_test.go',
    'internal/aws/medialive_s3.go',
    'internal/aws/catalog/medialive_test.go',
    'internal/aws/catalog/services_media2.go',
    'internal/aws/catalog/services_media2_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/medialive.json',
    'test/e2e/catalog_fixtures/medialive.json',
    'test/e2e/medialive_schedule.py',
    'test/e2e/medialive_channel.py',
    'tools/console/src/medialive-schedule.jsx',
    'tools/console/src/medialive-schedule.mjs',
    'tools/console/test/medialive-schedule.test.mjs',
    'tools/console/src/catalog.jsx',
    'formal/MediaLiveSchedule.tla',
    'formal/MediaLiveSchedule.cfg',
}
BASE_MODELS.add('HealthImagingImports')
BASE_INVARIANTS['HealthImagingImports'] = {
    'TypeOK',
    'DeletedDatastoreEmpty',
    'ImageSetsNeedActive',
    'ImageSetLimit',
    'LiveHasVersions',
    'FailedImportLeavesNothing',
    'ResultsOnlyFromCompleted',
    'TokenOneJob',
    'OptimisticVersions',
    'ProtectedNeedsForce',
    'NonPrimaryImportedOnce',
    'RevertCopiesTarget',
}
REQUIRED_MUTANTS['HealthImagingImports'] = {
    'ImportIntoCreatingDatastore',
    'IgnoreClientToken',
    'KeepFailedImport',
    'FailedJobWritesResults',
    'ExceedImageSetLimit',
    'AppendToNonPrimary',
    'AcceptStaleVersion',
    'EditProtectedWithoutForce',
    'RevertCopiesLatest',
    'DeleteImageSetKeepsVersions',
    'DeleteNonEmptyDatastore',
}
REQUIRED_SOURCE_SCOPES['HealthImagingImports'] = {
    'internal/aws/catalog/medicalimaging.go',
    'internal/aws/catalog/medicalimaging_imagesets.go',
    'internal/aws/catalog/medicalimaging_dicom.go',
    'internal/aws/catalog/medicalimaging_dicom_test.go',
    'internal/aws/catalog/medicalimaging_test.go',
    'internal/aws/catalog/services_health.go',
    'internal/aws/catalog/services_health_test.go',
    'internal/aws/catalog/models/medical-imaging.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/medicalimaging_s3.go',
    'internal/aws/medicalimaging_s3_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/medical-imaging.json',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/healthimaging_import.py',
    'tools/console/src/medicalimaging-imagesets.jsx',
    'tools/console/src/medicalimaging-imagesets.mjs',
    'tools/console/test/medicalimaging-imagesets.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/HealthImagingImports.tla',
    'formal/HealthImagingImports.cfg',
}


# HealthOmics reference imports: stores, import jobs, references, quotas and deletion.
BASE_MODELS.add('OmicsReferenceImport')
BASE_INVARIANTS['OmicsReferenceImport'] = {
    'TypeOK',
    'StoreQuota',
    'ReferenceQuota',
    'ReferencesInLiveStore',
    'BytesMatchReferences',
    'OnlyGoodFilesStored',
    'JobsInLiveStore',
    'JobStatusTruth',
}
REQUIRED_MUTANTS['OmicsReferenceImport'] = {
    'CreateSecondStore',
    'IgnoreReferenceQuota',
    'DeleteStoreWithReferences',
    'ImportIntoMissingStore',
    'DeleteReferenceKeepsBytes',
    'StoreBadFile',
    'DeleteStoreKeepsJobs',
    'ReportCompletedAlways',
}
REQUIRED_SOURCE_SCOPES['OmicsReferenceImport'] = {
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/omics.json',
    'internal/aws/catalog/omics_readsets.go',
    'internal/aws/catalog/omics_readsets_test.go',
    'internal/aws/catalog/omics_references.go',
    'internal/aws/catalog/omics_references_test.go',
    'internal/aws/catalog/omics_workflows.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services_health.go',
    'internal/aws/catalog/services_health_test.go',
    'internal/aws/omics_bridge.go',
    'internal/aws/omics_bridge_test.go',
    'internal/server/server.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/omics.json',
    'test/e2e/omics_references.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/omics-references.jsx',
    'tools/console/src/omics-references.mjs',
    'tools/console/test/omics-references.test.mjs',
}

BASE_MODELS.add('M2ApplicationVersions')
BASE_INVARIANTS['M2ApplicationVersions'] = {
    'TypeOK',
    'RegionIsolation',
    'WithinQuota',
    'VersionsKept',
    'DefinitionsImmutable',
    'UpdateStoresDefinition',
    'UniqueEnvNames',
    'RefusedFrame',
}
REQUIRED_MUTANTS['M2ApplicationVersions'] = {
    'CreateAppStoresUntyped',
    'CreateAppInEveryRegion',
    'CreateAppPastQuota',
    'DeleteKeepsVersions',
    'UpdateRewritesFirstVersion',
    'KeepStoresFixedDefinition',
    'EnvNameUniqueInRegionOnly',
    'CreateAppIgnoresDeny',
    'UpdateIgnoresStale',
    'UpdateIgnoresDeny',
    'EnvIgnoresNetwork',
    'DeleteEnvIgnoresDeny',
}
REQUIRED_SOURCE_SCOPES['M2ApplicationVersions'] = {
    'internal/aws/catalog/m2_versions.go',
    'internal/aws/catalog/m2_test.go',
    'internal/aws/catalog/m2_sources.go',
    'internal/aws/catalog/m2_history.go',
    'internal/aws/catalog/m2_lifecycle.go',
    'internal/aws/catalog/m2_jobs.go',
    'internal/aws/catalog/m2_data_sets.go',
    'internal/aws/catalog/m2_batch_test.go',
    'internal/aws/container_logs.go',
    'internal/aws/container_logs_test.go',
    'test/e2e/m2_batch.py',
    'internal/aws/mainframe/cobol_compute.go',
    'internal/aws/mainframe/cobol_data.go',
    'internal/aws/mainframe/cobol_expressions.go',
    'internal/aws/mainframe/cobol_lex.go',
    'internal/aws/mainframe/cobol_numbers.go',
    'internal/aws/mainframe/cobol_parse.go',
    'internal/aws/mainframe/cobol_run.go',
    'internal/aws/mainframe/cobol_statements.go',
    'internal/aws/mainframe/cobol_test.go',
    'internal/aws/mainframe/jcl.go',
    'internal/aws/mainframe/job.go',
    'internal/aws/mainframe/job_test.go',
    'internal/aws/mainframe/mainframe.go',
    'internal/aws/mainframe/utilities.go',
    'internal/aws/catalog/services_migration.go',
    'internal/aws/catalog/services_migration_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/openapi.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/m2.json',
    'internal/aws/m2_references.go',
    'internal/aws/m2_references_test.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/m2.json',
    'test/e2e/m2_environments.py',
    'test/e2e/aws_catalog_fixtures.py',
    'formal/M2ApplicationVersions.tla',
    'formal/M2ApplicationVersions.cfg',
    'tools/console/src/m2-versions.jsx',
    'tools/console/src/m2-versions.mjs',
    'tools/console/test/m2-versions.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}


# AWS IoT SiteWise asset models, assets, associations and ingestion: deletion guards, hierarchy, timestamp window, ACTIVE rules, atomic refusal and Region isolation.
BASE_MODELS.add('SiteWiseAssets')
BASE_INVARIANTS['SiteWiseAssets'] = {
    'TypeOK',
    'FailedWriteFrame',
    'AssetModelExists',
    'HierarchyChildExists',
    'AssociationValid',
    'Acyclic',
    'ValuesOfLiveAssets',
    'TimestampWindow',
    'ActiveOnly',
    'RegionFrame',
}
REQUIRED_MUTANTS['SiteWiseAssets'] = {
    'CorruptAssetModel',
    'IgnoreExplicitDeny',
    'AcceptImplicitDeny',
    'CommitInvalidInput',
    'CommitAfterStorageFailure',
    'DeleteModelWithAssets',
    'DeleteReferencedModel',
    'CreateModelWithoutChild',
    'AssociateWrongModel',
    'DeleteLinkedAsset',
    'AllowCycle',
    'KeepValuesOfDeletedAsset',
    'IgnoreTimestampWindow',
    'CreateFromCreatingModel',
    'IngestIntoCreatingAsset',
    'CreateModelInEveryRegion',
}
REQUIRED_SOURCE_SCOPES['SiteWiseAssets'] = {
    'formal/SiteWiseAssets.cfg',
    'formal/SiteWiseAssets.tla',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/iotsitewise.json',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/sitewise.go',
    'internal/aws/catalog/sitewise_faults_test.go',
    'internal/aws/catalog/sitewise_test.go',
    'internal/aws/catalog/sitewise_values.go',
    'internal/aws/catalog/store.go',
    'internal/server/web/app.js',
    'test/e2e/aws_catalog_fixtures.py',
    'test/e2e/catalog_fixtures/iotsitewise.json',
    'test/e2e/iot_sitewise_workflow.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/sitewise-assets.jsx',
    'tools/console/src/sitewise-assets.mjs',
    'tools/console/test/sitewise-assets.test.mjs',
}

BASE_MODELS.add('DataZoneSubscriptions')
BASE_INVARIANTS['DataZoneSubscriptions'] = {
    'TypeOK',
    'AcceptedHasSubscription',
    'DecidedByPublisher',
    'RevokedByPublisher',
    'FreshAcceptance',
    'NoSelfSubscription',
    'RequesterOwnsSubscriber',
    'OnePendingPerProject',
    'OneApprovedPerProject',
    'RevokeBeforeDelete',
    'NoOrphans',
    'AuthorizedChange',
}
REQUIRED_MUTANTS['DataZoneSubscriptions'] = {
    'AcceptByAnyMember',
    'RejectByAnyMember',
    'AcceptStaleListing',
    'AcceptWithoutSubscription',
    'AllowSelfSubscription',
    'RequestForForeignProject',
    'DuplicatePendingRequest',
    'RequestBesideApproved',
    'AutoApproveAnyRequester',
    'WithdrawAccepted',
    'RevokeByAnyMember',
    'DeleteWithLiveSubscription',
    'DeleteKeepsRequests',
    'IgnoreDecision',
}
REQUIRED_SOURCE_SCOPES['DataZoneSubscriptions'] = {
    'internal/aws/catalog/openapi.go',
    'test/e2e/aws_catalog_fixtures.py',
    'formal/DataZoneSubscriptions.cfg',
    'formal/DataZoneSubscriptions.tla',
    'internal/aws/catalog/datazone.go',
    'internal/aws/catalog/datazone_asset.go',
    'internal/aws/catalog/datazone_listing.go',
    'internal/aws/catalog/datazone_rules_test.go',
    'internal/aws/catalog/datazone_subscription.go',
    'internal/aws/catalog/datazone_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/datazone.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/services_analytics2.go',
    'internal/aws/catalog/services_analytics2_test.go',
    'internal/server/web/app.js',
    'test/e2e/catalog_fixtures/datazone.json',
    'test/e2e/datazone_subscriptions.py',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/datazone-catalog.jsx',
    'tools/console/src/datazone-catalog.mjs',
    'tools/console/test/datazone-catalog.test.mjs',
}

BASE_MODELS.add('ChatbotNotificationSink')
BASE_INVARIANTS['ChatbotNotificationSink'] = {
    'TypeOK',
    'DeliveredHasMessage',
    'ExactFanout',
    'NoFailedRecord',
    'OnlyLiveConfigs',
}
REQUIRED_MUTANTS['ChatbotNotificationSink'] = {
    'FanoutIgnoresTopic',
    'DeliveryWithoutMessage',
    'FailedPublishStoresMessage',
    'KeepDeliveriesOnDelete',
}
REQUIRED_SOURCE_SCOPES['ChatbotNotificationSink'] = {
    'internal/aws/catalog/chatbot_sink.go',
    'internal/aws/catalog/chatbot_sink_test.go',
    'internal/aws/sns_store.go',
    'internal/aws/sns_chatbot_test.go',
    'internal/server/chatbot_sink.go',
    'internal/server/chatbot_sink_test.go',
    'formal/ChatbotNotificationSink.tla',
    'formal/ChatbotNotificationSink.cfg',
    'test/e2e/chatbot_sink.py',
}


# Amazon Cloud Directory: node and leaf link rules, directory states and refusals.
BASE_MODELS.add('CloudDirectoryGraph')
BASE_INVARIANTS['CloudDirectoryGraph'] = {
    'TypeOK',
    'NodeHasOneParent',
    'LeafHasNoChildren',
    'RootHasNoParent',
    'NoCycle',
    'LinkNamesUnique',
    'LinksJoinLiveObjects',
    'DepthBounded',
    'WritesOnlyWhenEnabled',
    'DeleteNeedsDisabled',
    'DeletedDirectoryIsEmpty',
    'RefusedRequestChangesNothing',
}
REQUIRED_MUTANTS['CloudDirectoryGraph'] = {
    'AllowLeafParent',
    'AttachRoot',
    'AllowSecondParent',
    'SkipCycleCheck',
    'DuplicateLinkName',
    'SkipDepthCheck',
    'DeleteLinkedObject',
    'CreateWhileDisabled',
    'DeleteEnabledDirectory',
    'KeepObjectsOnDelete',
    'IgnoreDeny',
}
REQUIRED_SOURCE_SCOPES['CloudDirectoryGraph'] = {
    'internal/aws/catalog/clouddirectory.go',
    'internal/aws/catalog/clouddirectory_directory.go',
    'internal/aws/catalog/clouddirectory_object.go',
    'internal/aws/catalog/clouddirectory_test.go',
    'internal/aws/catalog/clouddirectory_rules_test.go',
    'internal/aws/catalog/services_security2.go',
    'internal/aws/catalog/services_security2_test.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/clouddirectory.json',
    'test/e2e/catalog_fixtures/clouddirectory.json',
    'test/e2e/clouddirectory_graph.py',
    'tools/console/src/clouddirectory-graph.jsx',
    'tools/console/src/clouddirectory-graph.mjs',
    'tools/console/test/clouddirectory-graph.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'formal/CloudDirectoryGraph.tla',
    'formal/CloudDirectoryGraph.cfg',
}


# Amazon Quick Sight: dashboard sharing with groups, versions and SPICE ingestion.
BASE_MODELS.add('QuickSightSharing')
BASE_INVARIANTS['QuickSightSharing'] = {
    'TypeOK',
    'GrantsAreGroups',
    'SearchReflectsGrants',
    'PublishedExists',
    'DeniedChangesNothing',
    'FailedKeepsRows',
    'NoStaleImport',
}
REQUIRED_MUTANTS['QuickSightSharing'] = {
    'GrantToMissingGroup',
    'KeepGrantsOfDeletedGroup',
    'SearchIgnoresGrants',
    'DeletePublishedVersion',
    'PublishMissingVersion',
    'GrantWithoutAuthorization',
    'UpdateWithoutAuthorization',
    'FailedIngestionOverwritesRows',
    'IgnoreSourceChange',
}
REQUIRED_SOURCE_SCOPES['QuickSightSharing'] = {
    'internal/aws/catalog/quicksight_data.go',
    'internal/aws/catalog/quicksight_assets.go',
    'internal/aws/catalog/quicksight_test.go',
    'internal/aws/catalog/quicksight_boundaries_test.go',
    'internal/aws/catalog/quicksight_faults_test.go',
    'internal/aws/catalog/services_analytics2.go',
    'internal/aws/catalog/services_analytics2_test.go',
    'internal/aws/catalog/models/quicksight.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/openapi.go',
    'internal/server/server.go',
    'test/e2e/catalog_fixtures/quicksight.json',
    'test/e2e/quicksight_dashboard.py',
    'formal/QuickSightSharing.tla',
    'formal/QuickSightSharing.cfg',
    'tools/console/src/quicksight-panel.jsx',
    'tools/console/src/quicksight-panel.mjs',
    'tools/console/test/quicksight-panel.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}
BASE_MODELS.add('DeadlineTaskLifecycle')
BASE_INVARIANTS['DeadlineTaskLifecycle'] = {
    'TypeOK',
    'RefusedFrame',
    'AuthorizedChange',
    'ArchivedFrozen',
    'ArchiveSettled',
    'CancelKeepsFinished',
    'FailKeepsSucceeded',
    'SuspendKeepsFinished',
    'RequeueHoldsDependents',
    'ReleasedWhenSatisfied',
    'CanceledWhenDependencyFails',
}
REQUIRED_MUTANTS['DeadlineTaskLifecycle'] = {
    'StoreUnknownStatus',
    'ChangeOnRefusal',
    'SkipBulkAuthorization',
    'UpdateArchivedTask',
    'ArchiveUnsettled',
    'CancelFinished',
    'FailSucceeded',
    'SuspendFinished',
    'RequeueWithoutHold',
    'NeverRelease',
    'NeverCancelConsumers',
}
REQUIRED_SOURCE_SCOPES['DeadlineTaskLifecycle'] = {
    'internal/aws/catalog/deadline_jobs.go',
    'internal/aws/catalog/deadline_jobs_test.go',
    'internal/aws/catalog/deadline_template.go',
    'internal/aws/catalog/deadline_template_test.go',
    'internal/aws/catalog/services_ops2.go',
    'internal/aws/catalog/services_ops2_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/pcs_availability.go',
    'internal/aws/catalog/securityir.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/deadline.json',
    'test/e2e/catalog_fixtures/deadline.json',
    'test/e2e/deadline_jobs.py',
    'tools/console/src/deadline-jobs.jsx',
    'tools/console/src/deadline-jobs.mjs',
    'tools/console/test/deadline-jobs.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
    'internal/aws/catalog/openapi.go',
}

BASE_MODELS.add('ThinClientEnvironments')
BASE_INVARIANTS['ThinClientEnvironments'] = {
    'TypeOK',
    'CodedEnvironments',
    'CreateReplayAnswersFirst',
    'RefusalFrame',
    'RecordedDeleteIsGone',
    'PeerRegionFrame',
}
REQUIRED_MUTANTS['ThinClientEnvironments'] = {
    'CodeOutOfRange',
    'CreateWithoutActivationCode',
    'ReplayAnswersAnotherEnvironment',
    'DeniedCreateRecordsToken',
    'MismatchOverwritesToken',
    'DeniedDeleteRecordsToken',
    'DeleteMismatchDeletes',
    'RecordTokenWithoutDeleting',
    'DeleteTouchesPeerRegion',
    'ExpiryForgetsPeerTokens',
}
REQUIRED_SOURCE_SCOPES['ThinClientEnvironments'] = {
    'internal/aws/catalog/thinclient.go',
    'internal/aws/catalog/thinclient_test.go',
    'internal/aws/catalog/services_edge.go',
    'internal/aws/catalog/services_edge_test.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/workspaces-thin-client.json',
    'internal/aws/catalog/selection.json',
    'test/e2e/catalog_fixtures/workspaces-thin-client.json',
    'test/e2e/thinclient_environments.py',
    'tools/console/src/thinclient-environments.jsx',
    'tools/console/src/thinclient-environments.mjs',
    'tools/console/test/thinclient-environments.test.mjs',
    'tools/console/src/catalog.jsx',
    'internal/server/web/app.js',
    'tools/console/bundle-digests.json',
    'tools/console/bundle-inputs.json',
}

# Google Cloud services with a store of their own: one transaction for a change, its operation and its work; a result once.
BASE_MODELS.add('GCPServiceOperations')
BASE_INVARIANTS['GCPServiceOperations'] = {
    'TypeOK',
    'OneResource',
    'RefusedUnchanged',
    'OperationWithState',
    'AcceptedWorkKept',
    'WaitingEndsWithTarget',
    'NoFalseSuccess',
    'FailedImportStoresNothing',
    'ResultWithFinalState',
    'ResultOnce',
}
REQUIRED_MUTANTS['GCPServiceOperations'] = {
    'WriteBeforeCommit',
    'RollbackKeepsFirstWrite',
    'AcceptWithoutStoredWork',
    'StopLosesQueue',
    'CreateWaitsForDeletedTarget',
    'DeleteLeavesQueuedWork',
    'DeletionNeverEnds',
    'ReportWaitingAsDone',
    'ImportChecksOnce',
    'ImportWithoutOperation',
    'FailedImportStoresResource',
    'FailedImportIsDone',
    'RunWritesResult',
    'InterruptedRunIsDone',
    'RunEndedWorkAgain',
    'RecordEndTwice',
}
REQUIRED_SOURCE_SCOPES['GCPServiceOperations'] = {
    'internal/gcp/batch/batch_test.go',
    'internal/gcp/batch/http.go',
    'internal/gcp/batch/store.go',
    'internal/gcp/batch/worker.go',
    'internal/gcp/bigquery/bigquery_test.go',
    'internal/gcp/bigquery/jobs.go',
    'internal/gcp/bigtable/admin.go',
    'internal/gcp/bigtable/bigtable_test.go',
    'internal/gcp/bigtable/store.go',
    'internal/gcp/catalog/apis_lustre.go',
    'internal/gcp/catalog/apis_lustre_test.go',
    'internal/gcp/catalog/edges_test.go',
    'internal/gcp/catalog/engine.go',
    'internal/gcp/catalog/flat.go',
    'internal/gcp/catalog/semantics.go',
    'internal/gcp/catalog/storage_faults_test.go',
    'internal/gcp/catalog/store.go',
    'internal/gcp/cloudsql/cloudsql_test.go',
    'internal/gcp/cloudsql/store.go',
    'internal/gcp/dataflow/dataflow_test.go',
    'internal/gcp/dataflow/jobs.go',
    'internal/gcp/dataflow/worker.go',
    'internal/gcp/earthengine/assets.go',
    'internal/gcp/earthengine/earthengine_test.go',
    'internal/gcp/earthengine/imports.go',
    'internal/gcp/internal/retention/retention.go',
    'internal/gcp/internal/retention/retention_test.go',
    'internal/gcp/mediacdn/mediacdn_test.go',
    'internal/gcp/mediacdn/store.go',
    'test/e2e/gcp_services_browser.py',
}

# Messages of Claude Platform on AWS share the slots of Bedrock Runtime.
REQUIRED_SOURCE_SCOPES['BedrockRuntimeAdmission'] |= {
    'internal/aws/claudeplatform_gateway.go',
    'internal/aws/claudeplatform_inference.go',
    'internal/server/claude_platform.go',
}

# Workspaces and files of Claude Platform on AWS.
BASE_MODELS.add('ClaudePlatformFiles')
BASE_INVARIANTS['ClaudePlatformFiles'] = {'TypeOK', 'AuthorizationFirst', 'RefusalKeepsFiles', 'OwnFilesOnly', 'FilesNeedActiveWorkspace', 'ExpiredFilesGo', 'DefaultStays'}
REQUIRED_MUTANTS['ClaudePlatformFiles'] = {
    'LookupBeforeAuthorization', 'OmitAuthorization', 'OmitFileWorkspace', 'AdmitArchivedWorkspace', 'KeepFilesOfArchivedWorkspace',
    'KeepExpiredBytes', 'KeepOldMetadata', 'SweepOnRefusal', 'ArchiveDefault',
}
REQUIRED_SOURCE_SCOPES['ClaudePlatformFiles'] = {
    'internal/aws/claudeplatform/files.go',
    'internal/aws/claudeplatform/store.go',
    'internal/aws/claudeplatform/workspaces.go',
    'internal/aws/claudeplatform_gateway.go',
    'internal/aws/claudeplatform_gateway_test.go',
    'internal/aws/s3.go',
    'internal/aws/signing_names.go',
    'internal/aws/ssm.go',
    'internal/server/claude_platform.go',
    'internal/server/server.go',
}

# AWS Supply Chain: records of events and flows, client tokens, runs and deletion.
BASE_MODELS.add('SupplyChainLake')
BASE_INVARIANTS['SupplyChainLake'] = {
    'TypeOK',
    'RunAfterPut',
    'EventWhole',
    'TokenStoresOnce',
    'OneRunPerPut',
    'FailedRunStoresNothing',
    'RightsAtEveryRun',
    'NothingLeftBehind',
}
REQUIRED_MUTANTS['SupplyChainLake'] = {
    'StoreIntoDeletedDataset',
    'RunOutlivesFlow',
    'PositionPassesPuts',
    'KeepFirstRecordOfWrongEvent',
    'IgnoreToken',
    'CommitPositionFirst',
    'ForgetFailedRun',
    'FailedRunKeepsRecords',
    'ReadWithoutRights',
    'DeleteLeavesRecords',
    'DeleteLeavesRuns',
}
REQUIRED_SOURCE_SCOPES['SupplyChainLake'] = {
    'internal/aws/catalog/models/supplychain.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/supplychain.go',
    'internal/aws/catalog/supplychain_entities.txt',
    'internal/aws/catalog/supplychain_flows.go',
    'internal/aws/catalog/supplychain_records.go',
    'internal/aws/catalog/supplychain_test.go',
    'internal/aws/supplychain_s3.go',
    'internal/aws/supplychain_s3_test.go',
    'test/e2e/catalog_fixtures/supplychain.json',
    'test/e2e/supplychain_workflow.py',
}

BASE_MODELS.add('ContinuumPackageDecisions')
BASE_INVARIANTS['ContinuumPackageDecisions'] = {
    'TypeOK',
    'BaselineDeniesUnlessExcepted',
    'ExceptionLiftsOnlyItsRule',
    'NoInformationNoDenial',
    'ReasonFollowsMode',
    'DecisionIsImmutable',
    'ExceptionNeedsItsPolicy',
    'ExceptedRuleStays',
}
REQUIRED_MUTANTS['ContinuumPackageDecisions'] = {
    'ApplyExpiredException',
    'ApplyToAnotherPackage',
    'PolicyExceptionLiftsBaseline',
    'BaselineExceptionLiftsPolicy',
    'InventMalice',
    'ReasonBeforeExceptions',
    'ReevaluateLater',
    'KeepExceptionsOfDeletedPolicy',
    'ChangeExceptedRule',
}
REQUIRED_SOURCE_SCOPES['ContinuumPackageDecisions'] = {
    'internal/aws/catalog/continuum.go',
    'internal/aws/catalog/continuum_packages.go',
    'internal/aws/catalog/continuum_test.go',
    'internal/aws/catalog/models/continuum.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/store.go',
    'internal/aws/catalog/securityir.go',
    'cmd/simulator/main.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'test/e2e/catalog_fixtures/continuum.json',
    'test/e2e/aws_catalog_fixtures.py',
    'internal/aws/catalog/describe.go',
    'tools/console/src/catalog.jsx',
}

BASE_MODELS.add('CFNCustomResourceStack')
BASE_INVARIANTS['CFNCustomResourceStack'] = {
    'TypeOK', 'CreateRunsOnce', 'FailureEndsCreation', 'CompleteIsWhole',
    'NativeOutlivesEffects', 'ReverseRemoval', 'DeleteFollowsCreate',
    'AcceptedAnswerIsUsed',
    'OnlyConfirmedHistory', 'RemovalIsAtomic', 'NoHistoryLeft',
    'InstanceStartsLast', 'NativeOutlivesInstance', 'InstanceStopsFirst',
}
REQUIRED_MUTANTS['CFNCustomResourceStack'] = {
    'RerunCreateAfterStop', 'CompleteWithoutAll', 'SkipDeleteAfterFailedCreate',
    'AcceptFailedDelete', 'DeleteInAnyOrder', 'DropAnswerAfterStop',
    'DeleteAfterRefusedCreate', 'DeleteAfterUnstartedCreate',
    'UnstartedCreateGoesOn',
    'LetOneMarkerCoverBothOwners', 'ClearHistoryBeforeCommit', 'IgnoreForeignHistory',
    'StartBeforeCustomResources', 'CompleteWithoutInstance', 'FailedStartGoesOn',
    'RemoveUnderInstance', 'CleanUpUnderInstance', 'AssumeStoppedAfterRestart',
}
REQUIRED_SOURCE_SCOPES['CFNCustomResourceStack'] = {
    'internal/aws/cloudformation.go',
    'internal/aws/cloudformation_custom.go',
    'internal/aws/cloudformation_custom_run.go',
    'internal/aws/cloudformation_custom_instance.go',
    'internal/aws/cloudformation_custom_instance_test.go',
    'internal/aws/cloudformation_instance.go',
    'internal/aws/cloudformation_custom_test.go',
    'internal/aws/cloudformation_events.go',
    'internal/aws/cloudformation_validate.go',
    'internal/aws/cloudformation_conditions_link.go',
    'internal/aws/s3_cloudformation.go',
    'internal/aws/servicecatalog_stacks.go',
    'internal/server/server.go',
    'internal/aws/cloudformation_custom_s3.go',
    'internal/aws/cloudformation_custom_s3_test.go',
    'internal/aws/s3_versions.go',
    'internal/aws/lambda_bridge.go',
    'internal/aws/lambda_bridge_s3.go',
}
BASE_MODELS.add('NetworkSecurityManager')
BASE_INVARIANTS['NetworkSecurityManager'] = {
    'TypeOK',
    'HighestPriorityWins',
    'UnprotectedIsProtected',
    'OverrideReplaces',
    'RetrofitApplies',
    'DraftWithoutEffect',
    'NothingLeft',
    'CustomerACLKept',
}
REQUIRED_MUTANTS['NetworkSecurityManager'] = {
    'LastPriorityWins',
    'KeepStaleConfiguration',
    'LeaveStageOpen',
    'IgnoreOverride',
    'SkipRetrofit',
    'ApplyDraft',
    'KeepUnusedACL',
    'KeepACLOfRemovedPolicy',
    'RemediateAnyway',
    'FirstPolicyDisablesAll',
    'RetrofitWithoutConsent',
}
REQUIRED_SOURCE_SCOPES['NetworkSecurityManager'] = {
    'internal/aws/catalog/nsm.go',
    'internal/aws/catalog/nsm_enforce.go',
    'internal/aws/catalog/services_nsm.go',
    'internal/aws/catalog/nsm_test.go',
    'internal/aws/nsm_firewalls.go',
    'internal/aws/nsm_firewalls_test.go',
    'internal/aws/wafv2_store.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/semantics.go',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/models/network-security-manager.json',
    'internal/server/server.go',
    'test/e2e/network_security_manager.py',
    'formal/NetworkSecurityManager.tla',
    'formal/NetworkSecurityManager.cfg',
}

BASE_MODELS.add('EVSSelfDeployed')
BASE_INVARIANTS['EVSSelfDeployed'] = {
    'TypeOK',
    'SubnetsLiveWithEnvironment',
    'NoDanglingRoute',
    'HostsNeverCreated',
    'UniqueHostNames',
    'CreatedHasSubnets',
}
REQUIRED_MUTANTS['EVSSelfDeployed'] = {
    'StoreWithoutSubnets',
    'KeepSubnetsOnDelete',
    'EC2DeletesUsedSubnet',
    'KeepRouteAssociation',
    'DeleteWithHosts',
    'PretendHostWorks',
    'ShareHostName',
    'PromoteStoredRequest',
}
REQUIRED_SOURCE_SCOPES['EVSSelfDeployed'] = {
    'internal/aws/catalog/evs.go',
    'internal/aws/catalog/evs_selfdeployed.go',
    'internal/aws/catalog/evs_test.go',
    'internal/aws/evs_network.go',
    'internal/aws/evs_network_test.go',
    'internal/aws/ec2_subnet_native.go',
    'internal/aws/ec2_route_association_native_store.go',
    'internal/aws/ec2_endpoint_network.go',
    'internal/aws/catalog/engine.go',
    'internal/aws/catalog/models/evs.json',
    'internal/server/server.go',
    'test/e2e/evs_environment.py',
    'formal/EVSSelfDeployed.tla',
    'formal/EVSSelfDeployed.cfg',
}

BASE_MODELS.add('CodeCatalystProjects')
BASE_INVARIANTS['CodeCatalystProjects'] = {
    'TypeOK',
    'ImportOnce',
    'Authority',
    'Admission',
    'AtomicFailure',
    'SpaceState',
    'ProjectState',
    'WorkflowLifetime',
    'Readback',
}
REQUIRED_MUTANTS['CodeCatalystProjects'] = {
    'ReplayOnRestart',
    'PartialImport',
    'OtherTeam',
    'IgnoreCredential',
    'IgnoreSelection',
    'AcceptInvalidInput',
    'AllowDuplicateProject',
    'DeleteOccupiedSpace',
    'SimulateRun',
    'CommitAfterRollback',
    'DiscloseDeniedRead',
    'DiscardSpaceEdit',
    'EditSibling',
    'KeepDeletedWorkflow',
    'RecreateWithWorkflow',
    'ExposeSiblingWorkflow',
}
REQUIRED_SOURCE_SCOPES['CodeCatalystProjects'] = {
    'internal/aws/codecatalyst/store.go',
    'internal/aws/codecatalyst/fixture.go',
    'internal/aws/codecatalyst/projects.go',
    'internal/aws/codecatalyst_gateway.go',
    'internal/aws/ssm.go',
    'internal/aws/s3.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'cmd/simulator/main.go',
    'tools/console/src/codecatalyst.jsx',
    'tools/console/src/codecatalyst.mjs',
    'internal/server/apidocs/codecatalyst.html',
    'internal/server/apidocs/codecatalyst.json',
    'internal/server/apidocs/codecatalyst-init.js',
    'test/e2e/codecatalyst.py',
}

BASE_MODELS.add('RePostMemberQuestions')
BASE_INVARIANTS['RePostMemberQuestions'] = {
    'TypeOK',
    'Lifetime',
    'Authority',
    'CurrentGrants',
    'AtomicRefusal',
    'QuestionState',
    'Visibility',
}
REQUIRED_MUTANTS['RePostMemberQuestions'] = {
    'OperatorImpersonates',
    'AcceptSelection',
    'SkipMapping',
    'OtherTeam',
    'OtherChannel',
    'AcceptInvalid',
    'ReportCommitFailureAsSuccess',
    'IgnoreSpaceRevocation',
    'IgnoreChannelRevocation',
    'AskWithoutAsker',
    'DeleteOtherAuthorsPost',
    'DeleteAfterRevocation',
    'HideRegisteredAdmin',
    'ListPrivateChannel',
    'DiscloseRefusedRead',
    'PublishRolledBackPost',
    'LoseAuthorship',
    'KeepDeletedPost',
    'LoseOnRestart',
    'OrphanOnDrop',
    'EraseWhenRevoked',
}
REQUIRED_SOURCE_SCOPES['RePostMemberQuestions'] = {
    'rust/crates/simulator/build.rs',
    'rust/crates/core/src/schema.rs',
    'internal/aws/catalog/repostspace_member.go',
    'internal/aws/catalog/repostspace_access.go',
    'internal/aws/catalog/services_business.go',
    'internal/server/repostspace_member.go',
    'internal/server/server.go',
    'internal/server/sakura_provider.go',
    'cmd/simulator/main.go',
    'tools/console/src/repostspace-member.jsx',
    'tools/console/src/repostspace-member.mjs',
    'internal/server/apidocs/repostspace-member.html',
    'internal/server/apidocs/repostspace-member.json',
    'internal/server/apidocs/repostspace-member-init.js',
    'test/e2e/repostspace_member.py',
}

BASE_MODELS.add('ConnectDecisions')
BASE_INVARIANTS['ConnectDecisions'] = {
    'TypeOK',
    'Authority',
    'AtomicFailure',
    'CurrentAction',
    'ActionEffect',
    'SourceEffect',
    'Revision',
    'Lifetime',
    'Readback',
}
REQUIRED_MUTANTS['ConnectDecisions'] = {
    'AllowParticipant',
    'AllowSelection',
    'AllowOtherTeam',
    'IgnoreBadRows',
    'ExposeRefusedRead',
    'StoreAbortedBatch',
    'IgnoreStaleTicket',
    'AcceptTwice',
    'CompleteOnClick',
    'ChangeStockOnAccept',
    'PreserveChangedTarget',
    'ForgetProgress',
    'HideResolution',
    'MissRecurrence',
    'InventHistory',
    'KeepActionRevision',
    'ReuseOlderRevision',
    'KeepUpsertRevision',
    'KeepDeletedRow',
    'OrphanAfterDrop',
    'OrphanAfterRemoval',
    'LoseOnRestart',
    'DisplayWrongShortfall',
}
REQUIRED_SOURCE_SCOPES['ConnectDecisions'] = {
    'internal/aws/catalog/connect_decisions.go',
    'internal/aws/catalog/connect_decisions_test.go',
    'internal/aws/catalog/supplychain.go',
    'internal/aws/catalog/supplychain_records.go',
    'internal/server/connect_decisions.go',
    'internal/server/connect_decisions_test.go',
    'internal/server/local_fields.go',
    'internal/server/server.go',
    'tools/console/src/connect-decisions.jsx',
    'tools/console/src/connect-decisions.mjs',
    'internal/server/apidocs/connect-decisions.html',
    'internal/server/apidocs/connect-decisions.json',
    'internal/server/apidocs/connect-decisions-init.js',
    'test/e2e/connect_decisions.py',
}

BASE_MODELS.add('HealthAppointments')
BASE_INVARIANTS['HealthAppointments'] = {
    'TypeOK',
    'OperatorOnly',
    'AtomicFailure',
    'CurrentRevision',
    'ExclusiveSlot',
    'Admission',
    'SlotEffect',
    'Journal',
    'Lifetime',
    'Readback',
}
REQUIRED_MUTANTS['HealthAppointments'] = {
    'ParticipantAllowed',
    'SelectedIdentityAllowed',
    'ForeignTeamAllowed',
    'ConsoleHandoffAllowed',
    'InvalidFieldsAccepted',
    'PublishAbortedChanges',
    'ExposeRefusedRead',
    'StaleInteraction',
    'StaleEnd',
    'ReuseOldRevision',
    'KeepLookupRevision',
    'CompetingBooking',
    'BookTwice',
    'MoveUnbooked',
    'RescheduleToSameSlot',
    'CancelMissing',
    'DropPeer',
    'LookupMovesVisitor',
    'InterpreterMovesVisitor',
    'LostEntry',
    'WrongPreviousSlot',
    'FalseInterpreterBooking',
    'DuplicateStart',
    'RetainAfterEnd',
    'OrphanAfterDomainDeletion',
    'LoseOnRestart',
    'ShowPriorSchedule',
}
REQUIRED_SOURCE_SCOPES['HealthAppointments'] = {
    'internal/aws/healthappointments/appointments.go',
    'internal/aws/healthappointments/appointments_test.go',
    'internal/aws/catalog/connect_health.go',
    'internal/server/health_appointments.go',
    'internal/server/health_appointments_test.go',
    'internal/server/local_fields.go',
    'internal/server/server.go',
    'tools/console/src/connect-health-appointments.jsx',
    'tools/console/src/connect-health-appointments.mjs',
    'internal/server/apidocs/connect-health-appointments.html',
    'internal/server/apidocs/connect-health-appointments.json',
    'internal/server/apidocs/connect-health-appointments-init.js',
    'test/e2e/connect_health_appointments.py',
}

BASE_MODELS.add('DevOpsInvestigations')
BASE_INVARIANTS['DevOpsInvestigations'] = {
    'TypeOK',
    'Authority',
    'AtomicFailure',
    'Admission',
    'Evidence',
    'Finding',
    'TaskState',
    'Immutable',
    'Readback',
}
REQUIRED_MUTANTS['DevOpsInvestigations'] = {
    'AllowDeniedAction',
    'AllowForeignTeam',
    'IgnoreRegion',
    'IgnoreSpace',
    'SkipAlarmCheckOnCreate',
    'SkipAlarmCheckOnReplay',
    'SkipAlarmCheckAfterDeletion',
    'ReuseDifferentRequest',
    'ReuseDifferentFilter',
    'DiscloseRejectedCall',
    'CommitAbortedTask',
    'AllowMissingAlarm',
    'CancelCompleted',
    'MixMetrics',
    'SkipMinuteStart',
    'IncludeCurrentMinute',
    'MeasureMissingAsZero',
    'NoSamplePasses',
    'InclusiveGreater',
    'StrictGreater',
    'InclusiveLess',
    'StrictLess',
    'ExecutionStillActive',
    'CompleteOrdinaryTask',
    'OrphanOnDelete',
    'ChangeAlarm',
    'ReevaluateOnReplay',
    'ForgetOnRestart',
    'JournalUsesLiveData',
    'ReverseDefaultOrder',
    'RepeatFirstPage',
    'TaskLeaksEvidence',
}
REQUIRED_SOURCE_SCOPES['DevOpsInvestigations'] = {
    'internal/aws/catalog/devops_agent.go',
    'internal/aws/catalog/devops_agent_assets.go',
    'internal/aws/catalog/devops_agent_investigations.go',
    'internal/aws/catalog/devops_agent_test.go',
    'internal/aws/catalog/devops_agent_investigations_test.go',
    'internal/aws/cloudwatchmetrics/alarm_store.go',
    'internal/aws/cloudwatchmetrics/alarm_observation_test.go',
    'tools/console/src/catalog.jsx',
    'tools/console/src/devops-investigations.jsx',
    'tools/console/src/devops-investigations.mjs',
    'test/e2e/devops_investigations.py',
}

BASE_MODELS.add('MarketplaceAgreements')
BASE_INVARIANTS['MarketplaceAgreements'] = {
    'TypeOK',
    'Authority',
    'AtomicFailure',
    'Admission',
    'Lifecycle',
    'Immutable',
    'Readback',
}
REQUIRED_MUTANTS['MarketplaceAgreements'] = {
    'AllowDeniedAction',
    'IgnoreTeam',
    'IgnoreRegion',
    'UnknownProposal',
    'DifferentProposalReplay',
    'AllowStaleId',
    'CommitOnAbort',
    'LeakDeniedView',
    'OverwritePending',
    'SecondTrial',
    'AcceptTwice',
    'RetainExpiredDraft',
    'CancelExpired',
    'CancelTwice',
    'ReuseDraftId',
    'ForgetCancellation',
    'ForgetOnRestart',
    'ResetAgeOnReplay',
    'ReplayAcceptedInsteadOfDraft',
    'ListPending',
    'GrantBuyerAfterExpiry',
    'GrantSellerAfterCancellation',
    'IgnoreFilter',
    'ExtendTrial',
    'AllowInvalidBody',
    'RetryExpiredTrial',
}
REQUIRED_SOURCE_SCOPES['MarketplaceAgreements'] = {
    'internal/aws/catalog/marketplace_catalog.go',
    'internal/aws/catalog/marketplace_agreements.go',
    'internal/aws/catalog/marketplace_agreements_test.go',
    'internal/aws/catalog/models/marketplace-agreement.json',
    'internal/aws/catalog/models/marketplace-entitlement.json',
    'internal/aws/catalog/selection.json',
    'internal/aws/catalog/services.go',
    'internal/aws/catalog/engine.go',
    'tools/awsmodels/versions.json',
    'tools/console/src/catalog.jsx',
    'tools/console/src/marketplace-agreements.jsx',
    'tools/console/src/marketplace-agreements.mjs',
    'tools/console/test/marketplace-agreements.test.mjs',
    'test/e2e/marketplace_agreements.py',
}

BASE_MODELS.add('GatewayMethods')
BASE_INVARIANTS['GatewayMethods'] = {
    'TypeOK',
    'Ownership',
    'NoDuplicate',
    'CompleteWrite',
    'NoEarlyHandoff',
    'Failure',
    'Publication',
    'Cleanup',
}
REQUIRED_MUTANTS['GatewayMethods'] = {
    'UnsupportedSettings',
    'MissingSeal',
    'LateCallback',
    'OtherStack',
    'NoPermission',
    'IgnoreDrift',
    'AdoptMethod',
    'IgnorePolicy',
    'AlwaysCreate',
    'RepeatedResponse',
    'RewriteOnRepeat',
    'MissingCreate',
    'SkipResponse',
    'DropMappings',
    'EarlyReplacement',
    'IncompleteCleanup',
    'FalseSuccess',
    'RetireWrongKey',
    'LoseReplacement',
    'DeleteCurrent',
    'ForgetRetired',
    'KeepDeleted',
    'PublishBeforeReadback',
}
REQUIRED_SOURCE_SCOPES['GatewayMethods'] = {
    'internal/aws/provision/api_method.go',
    'internal/aws/provision/api_method_test.go',
    'internal/aws/provision/template.go',
    'internal/aws/provision/template_test.go',
    'internal/aws/provision/api_resource.go',
    'internal/aws/provision_channel.go',
    'internal/aws/provision_stacks.go',
    'internal/aws/provision_api_method.go',
    'internal/aws/provision_api_method_test.go',
    'internal/aws/provision_paths_test.go',
    'test/e2e/apigateway_methods.py',
}

BASE_MODELS.add('GitHubAppGrants')
BASE_INVARIANTS['GitHubAppGrants'] = {
    'TypeOK',
    'Admission',
    'ExactGrant',
    'Installations',
    'Lifetime',
    'Authority',
    'LocalOnly',
    'PinnedIdentity',
    'Available',
}
REQUIRED_MUTANTS['GitHubAppGrants'] = {
    'ForeignApp',
    'UnknownInstallation',
    'OverCapacity',
    'AllowWrite',
    'StaleAtIssue',
    'ForeignRepository',
    'IgnoreNarrowing',
    'CrossInstallation',
    'ExpandPermissions',
    'AllUserInstallations',
    'WrongAppCredential',
    'ExpiredList',
    'RevokedList',
    'ExpiredClone',
    'RevokedClone',
    'ReadOutsideGrant',
    'MetadataReadsContent',
    'UserClone',
    'OtherUserRepository',
    'OffsiteLookup',
    'AdoptChangedID',
    'AdoptDifferentOwner',
    'ReturnHidden',
    'RejectValidClone',
}
REQUIRED_SOURCE_SCOPES['GitHubAppGrants'] = {
    'cmd/simulator/github_app.go',
    'cmd/simulator/main.go',
    'internal/githubapp/forgejo.go',
    'internal/githubapp/grants.go',
    'internal/githubapp/service.go',
}

BASE_MODELS.add('SakuraAppRunConsole')
BASE_INVARIANTS['SakuraAppRunConsole'] = {
    'TypeOK',
    'Capability',
    'CurrentRead',
    'Projection',
    'OneAtATime',
    'Operation',
    'CurrentWrite',
    'ReadAgain',
}
REQUIRED_MUTANTS['SakuraAppRunConsole'] = {
    'IgnoreOptIn',
    'AdmitForeignEndpoint',
    'PriorContext',
    'EarlierRead',
    'TreatReadFailureAsMissing',
    'WrongApplication',
    'AcceptRuntimeClaim',
    'RepeatSubmit',
    'RegisterAfterDenial',
    'AllowOverLimit',
    'PatchComponents',
    'SkipNameCheck',
    'RetiredWrite',
    'KeepFormOnFailure',
    'ReuseSavedView',
    'LoseCreatedApplication',
}
REQUIRED_SOURCE_SCOPES['SakuraAppRunConsole'] = {
    'internal/server/sakura_provider.go',
    'test/e2e/sakura_apprun_console.py',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/main.jsx',
    'tools/console/src/sakura-apprun.jsx',
    'tools/console/src/sakura-apprun.mjs',
    'tools/console/src/sakura-console.jsx',
    'tools/console/test/sakura-apprun.test.mjs',
}

BASE_MODELS.add('ROSAClusters')
BASE_INVARIANTS['ROSAClusters'] = {
    'TypeOK',
    'Isolation',
    'OwnerOnly',
    'Atomic',
    'Capacity',
    'PendingOnly',
    'Workers',
    'ReadScope',
    'Identity',
    'Admission',
}
REQUIRED_MUTANTS['ROSAClusters'] = {
    'IgnoreOptIn',
    'AllowWrongOwner',
    'AcceptForeignActor',
    'DiscloseOnRefusal',
    'ReadPeer',
    'ChangePeer',
    'CommitPreview',
    'IgnoreCancellation',
    'ReuseName',
    'SkipCommitLimit',
    'BelowMinimum',
    'AboveMaximum',
    'IgnoreZones',
    'DenyValidWorkers',
    'ReportReady',
    'ReuseID',
    'PatchIdentity',
    'DeleteRecreated',
    'KeepDeleted',
}
REQUIRED_SOURCE_SCOPES['ROSAClusters'] = {
    'rust/crates/core/src/schema.rs',
    'cmd/simulator/main.go',
    'internal/rosa/provider.go',
    'internal/rosa/provider_test.go',
    'internal/rosa/reference.go',
    'internal/rosa/store.go',
    'internal/server/rosa.go',
    'internal/server/server.go',
    'test/e2e/rosa.py',
    'test/e2e/rosa_console.py',
    'test/sdk/rosa/main.go',
    'tools/console/src/rosa.jsx',
    'tools/console/src/rosa.mjs',
    'tools/console/test/rosa.test.mjs',
}

BASE_MODELS.add('SakuraObjectStorageConsole')
BASE_INVARIANTS['SakuraObjectStorageConsole'] = {
    'TypeOK',
    'Discovery',
    'CurrentRead',
    'Projection',
    'ManagementOnly',
    'SelectedSite',
    'SingleAction',
    'Selection',
    'CheckedInput',
    'SameTarget',
    'CurrentWrite',
    'Readback',
}
REQUIRED_MUTANTS['SakuraObjectStorageConsole'] = {
    'Disabled',
    'ForeignEndpoint',
    'NonOwner',
    'PriorIdentity',
    'PriorSite',
    'EnrollAfterDenial',
    'DanglingControl',
    'InvalidUsage',
    'ForgetSave',
    'ShowKeys',
    'CallDataAPI',
    'FixedClusterID',
    'Replay',
    'CloseWithBuckets',
    'EditMissingPermission',
    'SkipConfirmation',
    'AllowBadControls',
    'DeleteReplacement',
    'OverwritePermission',
    'StaleAcknowledgement',
    'RepeatPost',
    'FalseSuccess',
}
REQUIRED_SOURCE_SCOPES['SakuraObjectStorageConsole'] = {
    'internal/sakura/control/control.go',
    'internal/sakura/objectstorage/manage.go',
    'internal/sakura/objectstorage/store.go',
    'internal/server/sakura_provider.go',
    'internal/server/sakura_provider_test.go',
    'internal/server/server.go',
    'test/console/navigation.test.mjs',
    'test/e2e/sakura_object_storage_console.py',
    'tools/console/src/console-navigation.mjs',
    'tools/console/src/main.jsx',
    'tools/console/src/sakura-console.jsx',
    'tools/console/src/sakura-object-storage.jsx',
    'tools/console/src/sakura-object-storage.mjs',
    'tools/console/test/sakura-object-storage.test.mjs',
}

# Keep the Rust entry points under the same exact pins as their Go counterparts.
# Derive this from the reviewed pins, independently of the registry under test.
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'internal/core/store.go' in _scope:
        _scope.update({'rust/crates/simulator/build.rs', 'rust/crates/core/src/schema.rs'})
    if 'cmd/simulator/main.go' in _scope:
        _scope.update({
            'rust/crates/cli/generate.py',
            'rust/crates/cli/src/declarations.rs',
            'rust/crates/cli/src/lib.rs',
            'rust/crates/cli/src/main.rs',
            'rust/crates/cli/src/server.rs',
            'rust/crates/cli/src/startup.rs',
        })
    if 'internal/server/access.go' in _scope:
        _scope.update({
            'rust/crates/browser/src/lib.rs',
            'rust/crates/simulator/src/access.rs',
            'rust/crates/simulator/src/ingress.rs',
        })
    if 'internal/server/console_assets.go' in _scope:
        _scope.add('rust/crates/web/src/console.rs')
        _scope.update({'rust/crates/web/src/landing.rs', 'rust/crates/web/src/docs.rs',
                       'rust/crates/web/build.rs'})
    if _scope.intersection({'cmd/simulator/local_sdk.go', 'cmd/simulator/main.go'}):
        _scope.update({
            'rust/crates/core/src/keys.rs',
        })
    if _scope.intersection({'internal/core/store.go'}):
        _scope.update({
            'rust/crates/core/src/clock.rs',
            'rust/crates/core/src/id.rs',
            'rust/crates/core/src/lib.rs',
            'rust/crates/simulator/src/native.rs',
        })
    if _scope.intersection({'internal/server/access.go', 'internal/server/console_handoff.go'}):
        _scope.update({
            'rust/crates/simulator/src/access/handoff.rs',
            'rust/crates/simulator/src/access/handoff/scope.rs',
            'rust/crates/rules/src/access.rs',
            'rust/crates/rules/src/handoff.rs',
        })
    # Rust storage and transport bindings.
    if _scope.intersection({
            'internal/core/store.go',
            'internal/core/object_snapshot.go',
    }):
        _scope.update({
            'rust/crates/core/src/store.rs',
            'rust/check-rules.py',
            'rust/crates/rules/src/lib.rs',
            'rust/crates/rules/src/store.rs',
        })
    if _scope.intersection({
            'internal/core/policy.go',
            'internal/core/policy_conditions.go',
    }):
        _scope.update({
            'rust/crates/core/src/policy.rs',
            'rust/crates/rules/src/policy.rs',
            'rust/crates/rules/src/policy/evaluate.rs',
            'rust/crates/rules/src/policy/validate.rs',
            'rust/crates/core/src/policy/identities.rs',
            'rust/crates/core/src/policy/parse.rs',
            'rust/crates/core/src/policy/tests.rs',
        })
    if _scope.intersection({
            'internal/websocket/websocket.go',
    }):
        _scope.update({
            'rust/crates/wire/src/websocket.rs',
            'rust/crates/wire/src/websocket/frame.rs',
        })
    if _scope.intersection({
            'internal/azure/arm/store.go',
            'internal/azure/blob/store.go',
            'internal/azure/queue/store.go',
            'internal/azure/table/store.go',
    }):
        _scope.update({
            'rust/crates/azure/src/schema.rs',
        })
    if _scope.intersection({
            'internal/gcp/storage/store.go',
            'internal/gcp/appengine/store.go',
            'internal/gcp/catalog/store.go',
            'internal/gcp/dns/store.go',
            'internal/gcp/errorreporting/store.go',
            'internal/gcp/trace/store.go',
            'internal/gcp/profiler/store.go',
            'internal/gcp/storage/factory.go',
    }):
        _scope.update({
            'rust/crates/gcp/src/schema.rs',
        })
    if _scope.intersection({
            'internal/aws/iam_builtin.go',
            'internal/aws/iam_managed.go',
    }):
        _scope.update({
            'rust/crates/aws/src/iam.rs',
            'rust/crates/aws/build.rs',
        })
    if _scope.intersection({
            'internal/aws/catalog/store.go',
            'internal/aws/catalog/standalone_account.go',
            'internal/aws/catalog/auditmanager_collect.go',
            'internal/aws/kms_grants.go',
            'internal/aws/secret_store.go',
            'internal/aws/cloudwatch_logs_store.go',
            'internal/aws/cloudwatchmetrics/alarm_store.go',
            'internal/aws/organizations/store.go',
            'internal/aws/application_scaling_store.go',
            'internal/aws/catalog/guardduty_findings.go',
            'internal/aws/catalog/fsx_files.go',
            'internal/aws/catalog/cloud9_memberships.go',
            'internal/aws/catalog/codeguruprofiler_profiles.go',
            'internal/aws/catalog/migration_inventory.go',
            'internal/aws/catalog/cloudmap.go',
            'internal/aws/catalog/kinesis_records.go',
            'internal/aws/catalog/kinesisvideo_fragments.go',
    }):
        _scope.update({
            'rust/crates/aws/src/schema.rs',
        })

# Provider-owned initialization remains in the same startup transaction.
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/core/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/simulator/src/schema.rs',
            'rust/crates/simulator/src/lib.rs',
            'rust/crates/sakura/src/schema.rs',
            'rust/crates/sakura/src/lib.rs',
            'rust/crates/partners/src/schema.rs',
            'rust/crates/partners/src/lib.rs',
            'rust/crates/aws/src/schema.rs',
            'rust/crates/aws/src/lib.rs',
        })
    if 'rust/crates/core/src/keys.rs' in _scope:
        _scope.update({
            'rust/crates/aws/src/keys.rs',
            'rust/crates/aws/src/lib.rs',
        })
    if 'rust/crates/azure/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/azure/src/lib.rs',
        })
    if 'rust/crates/gcp/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/gcp/src/lib.rs',
        })
    if 'rust/crates/aws/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/aws/src/lib.rs',
        })
    if 'rust/crates/aws/src/iam.rs' in _scope:
        _scope.update({
            'rust/crates/aws/src/lib.rs',
        })

# Reference document generators share the provider model inputs.
for _model in (
        'ApplicationScalingWorker',
        'KinesisStreamRecords',
        'TimestreamRecordLifecycle',
):
    REQUIRED_SOURCE_SCOPES[_model].update({
        'rust/crates/web/build/aws.rs',
        'rust/crates/web/src/reference/aws.rs',
        'rust/crates/web/src/reference/aws/extended.rs',
        'rust/crates/web/src/reference/aws/json_protocol.rs',
        'rust/crates/web/src/reference/aws/query.rs',
        'rust/crates/web/src/reference/aws/query/form.rs',
        'rust/crates/web/src/reference/aws/rest.rs',
        'rust/crates/web/src/reference/aws/rest/media.rs',
        'rust/crates/web/src/reference/aws/rest/responses.rs',
        'rust/crates/web/src/reference/aws/shape.rs',
    })
for _model in (
        'AzureQueueOwnerAccess',
):
    REQUIRED_SOURCE_SCOPES[_model].update({
        'rust/crates/web/build/azure.rs',
        'rust/crates/web/src/reference/azure.rs',
        'rust/crates/web/src/reference/azure/schema.rs',
        'rust/crates/web/src/reference/azure_data.rs',
        'rust/crates/web/src/reference/azure_data/queue.rs',
    })
for _model in (
        'ROSAClusters',
):
    REQUIRED_SOURCE_SCOPES[_model].update({
        'rust/crates/web/build/partners.rs',
        'rust/crates/web/src/reference/partners.rs',
        'rust/crates/web/src/reference/partners/rosa.rs',
        'rust/crates/web/src/reference/partners/vmware.rs',
    })
for _model in (
        'CrossSiteNetworkMutation',
        'GCPInterconnectLocationDirectory',
        'GCPServiceOperations',
):
    REQUIRED_SOURCE_SCOPES[_model].update({
        'rust/crates/web/build/gcp.rs',
        'rust/crates/web/src/reference/gcp.rs',
    })
for _model in (
        'LandingAccessAdmission',
):
    REQUIRED_SOURCE_SCOPES[_model].update({
        'rust/crates/web/src/lib.rs',
        'rust/crates/web/src/reference.rs',
    })

# Console catalog endpoint bindings.
if 'CostExplorerMeasuredQueries' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CostExplorerMeasuredQueries'].update({
        'rust/crates/web/src/reference/aws/descriptors.rs',
    })
if 'BudgetUsageThreshold' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['BudgetUsageThreshold'].update({
        'rust/crates/web/src/reference/aws/descriptors.rs',
    })
if 'OutpostsSiteInventory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['OutpostsSiteInventory'].update({
        'rust/crates/web/src/reference/aws/descriptors.rs',
    })
if 'ContinuumPackageDecisions' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ContinuumPackageDecisions'].update({
        'rust/crates/web/src/reference/aws/descriptors.rs',
    })
if 'CrossSiteNetworkMutation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CrossSiteNetworkMutation'].update({
        'rust/crates/web/src/reference/gcp/descriptors.rs',
    })
if 'GCPInterconnectLocationDirectory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['GCPInterconnectLocationDirectory'].update({
        'rust/crates/web/src/reference/gcp/descriptors.rs',
    })
if 'GCPServiceOperations' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['GCPServiceOperations'].update({
        'rust/crates/web/src/reference/gcp/descriptors.rs',
    })
if 'AzureQueueOwnerAccess' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AzureQueueOwnerAccess'].update({
        'rust/crates/web/src/reference/azure/descriptors/types.rs',
        'rust/crates/web/src/reference/azure/descriptors.rs',
    })

# Rule and provider routing boundaries.
if 'ObjectStore' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ObjectStore'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/buckets/attributes/checksum.rs',
        'rust/crates/aws/src/buckets/attributes/mime.rs',
        'rust/crates/aws/src/buckets/attributes/multipart.rs',
        'rust/crates/aws/src/buckets/attributes.rs',
        'rust/crates/aws/src/buckets/batch/document.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/config/document.rs',
        'rust/crates/aws/src/buckets/config/saved.rs',
        'rust/crates/aws/src/buckets/config/tests.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/copy.rs',
        'rust/crates/aws/src/buckets/lifecycle/lexical.rs',
        'rust/crates/aws/src/buckets/lifecycle/document.rs',
        'rust/crates/aws/src/buckets/lifecycle/sweep.rs',
        'rust/crates/aws/src/buckets/lifecycle/tests.rs',
        'rust/crates/aws/src/buckets/lifecycle.rs',
        'rust/crates/aws/src/buckets/listing/cursor.rs',
        'rust/crates/aws/src/buckets/listing/response.rs',
        'rust/crates/aws/src/buckets/listing/tests.rs',
        'rust/crates/aws/src/buckets/listing.rs',
        'rust/crates/aws/src/buckets/multipart/completion.rs',
        'rust/crates/aws/src/buckets/multipart/listing.rs',
        'rust/crates/aws/src/buckets/multipart/state.rs',
        'rust/crates/aws/src/buckets/multipart/tests.rs',
        'rust/crates/aws/src/buckets/multipart.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/public_access/audit.rs',
        'rust/crates/aws/src/buckets/public_access/tests.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/tests.rs',
        'rust/crates/aws/src/buckets/versioning/listing.rs',
        'rust/crates/aws/src/buckets/versioning/tests.rs',
        'rust/crates/aws/src/buckets/versioning.rs',
        'rust/crates/aws/src/buckets/versions/tests.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/buckets/xml/tests.rs',
        'rust/crates/rules/src/buckets/attributes.rs',
        'rust/crates/rules/src/buckets/batch.rs',
        'rust/crates/rules/src/buckets/config/tests.rs',
        'rust/crates/rules/src/buckets/config/unicode.rs',
        'rust/crates/rules/src/buckets/config.rs',
        'rust/crates/rules/src/buckets/copy.rs',
        'rust/crates/rules/src/buckets/lifecycle.rs',
        'rust/crates/rules/src/buckets/listing.rs',
        'rust/crates/rules/src/buckets/multipart/checksum.rs',
        'rust/crates/rules/src/buckets/multipart.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/buckets/public_access.rs',
        'rust/crates/rules/src/buckets/versioning.rs',
        'rust/crates/rules/src/buckets/versions.rs',
    })
if 'S3Versions' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3Versions'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/buckets/attributes/checksum.rs',
        'rust/crates/aws/src/buckets/attributes/mime.rs',
        'rust/crates/aws/src/buckets/attributes/multipart.rs',
        'rust/crates/aws/src/buckets/attributes.rs',
        'rust/crates/aws/src/buckets/batch/document.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/config/document.rs',
        'rust/crates/aws/src/buckets/config/saved.rs',
        'rust/crates/aws/src/buckets/config/tests.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/copy.rs',
        'rust/crates/aws/src/buckets/lifecycle/lexical.rs',
        'rust/crates/aws/src/buckets/lifecycle/document.rs',
        'rust/crates/aws/src/buckets/lifecycle/sweep.rs',
        'rust/crates/aws/src/buckets/lifecycle/tests.rs',
        'rust/crates/aws/src/buckets/lifecycle.rs',
        'rust/crates/aws/src/buckets/listing/cursor.rs',
        'rust/crates/aws/src/buckets/listing/response.rs',
        'rust/crates/aws/src/buckets/listing/tests.rs',
        'rust/crates/aws/src/buckets/listing.rs',
        'rust/crates/aws/src/buckets/multipart/completion.rs',
        'rust/crates/aws/src/buckets/multipart/listing.rs',
        'rust/crates/aws/src/buckets/multipart/state.rs',
        'rust/crates/aws/src/buckets/multipart/tests.rs',
        'rust/crates/aws/src/buckets/multipart.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/public_access/audit.rs',
        'rust/crates/aws/src/buckets/public_access/tests.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/tests.rs',
        'rust/crates/aws/src/buckets/versioning/listing.rs',
        'rust/crates/aws/src/buckets/versioning/tests.rs',
        'rust/crates/aws/src/buckets/versioning.rs',
        'rust/crates/aws/src/buckets/versions/tests.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/buckets/xml/tests.rs',
        'rust/crates/rules/src/buckets/attributes.rs',
        'rust/crates/rules/src/buckets/batch.rs',
        'rust/crates/rules/src/buckets/config/tests.rs',
        'rust/crates/rules/src/buckets/config/unicode.rs',
        'rust/crates/rules/src/buckets/config.rs',
        'rust/crates/rules/src/buckets/copy.rs',
        'rust/crates/rules/src/buckets/lifecycle.rs',
        'rust/crates/rules/src/buckets/listing.rs',
        'rust/crates/rules/src/buckets/multipart/checksum.rs',
        'rust/crates/rules/src/buckets/multipart.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/buckets/public_access.rs',
        'rust/crates/rules/src/buckets/versioning.rs',
        'rust/crates/rules/src/buckets/versions.rs',
    })
if 'S3MultipartState' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3MultipartState'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/buckets/attributes/checksum.rs',
        'rust/crates/aws/src/buckets/attributes/mime.rs',
        'rust/crates/aws/src/buckets/attributes/multipart.rs',
        'rust/crates/aws/src/buckets/attributes.rs',
        'rust/crates/aws/src/buckets/batch/document.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/config/document.rs',
        'rust/crates/aws/src/buckets/config/saved.rs',
        'rust/crates/aws/src/buckets/config/tests.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/copy.rs',
        'rust/crates/aws/src/buckets/lifecycle/lexical.rs',
        'rust/crates/aws/src/buckets/lifecycle/document.rs',
        'rust/crates/aws/src/buckets/lifecycle/sweep.rs',
        'rust/crates/aws/src/buckets/lifecycle/tests.rs',
        'rust/crates/aws/src/buckets/lifecycle.rs',
        'rust/crates/aws/src/buckets/listing/cursor.rs',
        'rust/crates/aws/src/buckets/listing/response.rs',
        'rust/crates/aws/src/buckets/listing/tests.rs',
        'rust/crates/aws/src/buckets/listing.rs',
        'rust/crates/aws/src/buckets/multipart/completion.rs',
        'rust/crates/aws/src/buckets/multipart/listing.rs',
        'rust/crates/aws/src/buckets/multipart/state.rs',
        'rust/crates/aws/src/buckets/multipart/tests.rs',
        'rust/crates/aws/src/buckets/multipart.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/public_access/audit.rs',
        'rust/crates/aws/src/buckets/public_access/tests.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/tests.rs',
        'rust/crates/aws/src/buckets/versioning/listing.rs',
        'rust/crates/aws/src/buckets/versioning/tests.rs',
        'rust/crates/aws/src/buckets/versioning.rs',
        'rust/crates/aws/src/buckets/versions/tests.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/buckets/xml/tests.rs',
        'rust/crates/rules/src/buckets/attributes.rs',
        'rust/crates/rules/src/buckets/batch.rs',
        'rust/crates/rules/src/buckets/config/tests.rs',
        'rust/crates/rules/src/buckets/config/unicode.rs',
        'rust/crates/rules/src/buckets/config.rs',
        'rust/crates/rules/src/buckets/copy.rs',
        'rust/crates/rules/src/buckets/lifecycle.rs',
        'rust/crates/rules/src/buckets/listing.rs',
        'rust/crates/rules/src/buckets/multipart/checksum.rs',
        'rust/crates/rules/src/buckets/multipart.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/buckets/public_access.rs',
        'rust/crates/rules/src/buckets/versioning.rs',
        'rust/crates/rules/src/buckets/versions.rs',
    })
if 'FirehoseS3Delivery' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['FirehoseS3Delivery'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/buckets/attributes/checksum.rs',
        'rust/crates/aws/src/buckets/attributes/mime.rs',
        'rust/crates/aws/src/buckets/attributes/multipart.rs',
        'rust/crates/aws/src/buckets/attributes.rs',
        'rust/crates/aws/src/buckets/batch/document.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/config/document.rs',
        'rust/crates/aws/src/buckets/config/saved.rs',
        'rust/crates/aws/src/buckets/config/tests.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/copy.rs',
        'rust/crates/aws/src/buckets/lifecycle/lexical.rs',
        'rust/crates/aws/src/buckets/lifecycle/document.rs',
        'rust/crates/aws/src/buckets/lifecycle/sweep.rs',
        'rust/crates/aws/src/buckets/lifecycle/tests.rs',
        'rust/crates/aws/src/buckets/lifecycle.rs',
        'rust/crates/aws/src/buckets/listing/cursor.rs',
        'rust/crates/aws/src/buckets/listing/response.rs',
        'rust/crates/aws/src/buckets/listing/tests.rs',
        'rust/crates/aws/src/buckets/listing.rs',
        'rust/crates/aws/src/buckets/multipart/completion.rs',
        'rust/crates/aws/src/buckets/multipart/listing.rs',
        'rust/crates/aws/src/buckets/multipart/state.rs',
        'rust/crates/aws/src/buckets/multipart/tests.rs',
        'rust/crates/aws/src/buckets/multipart.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/public_access/audit.rs',
        'rust/crates/aws/src/buckets/public_access/tests.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/tests.rs',
        'rust/crates/aws/src/buckets/versioning/listing.rs',
        'rust/crates/aws/src/buckets/versioning/tests.rs',
        'rust/crates/aws/src/buckets/versioning.rs',
        'rust/crates/aws/src/buckets/versions/tests.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/buckets/xml/tests.rs',
        'rust/crates/rules/src/buckets/attributes.rs',
        'rust/crates/rules/src/buckets/batch.rs',
        'rust/crates/rules/src/buckets/config/tests.rs',
        'rust/crates/rules/src/buckets/config/unicode.rs',
        'rust/crates/rules/src/buckets/config.rs',
        'rust/crates/rules/src/buckets/copy.rs',
        'rust/crates/rules/src/buckets/lifecycle.rs',
        'rust/crates/rules/src/buckets/listing.rs',
        'rust/crates/rules/src/buckets/multipart/checksum.rs',
        'rust/crates/rules/src/buckets/multipart.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/buckets/public_access.rs',
        'rust/crates/rules/src/buckets/versioning.rs',
        'rust/crates/rules/src/buckets/versions.rs',
    })
if 'CFNCustomResourceStack' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCustomResourceStack'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/buckets/attributes/checksum.rs',
        'rust/crates/aws/src/buckets/attributes/mime.rs',
        'rust/crates/aws/src/buckets/attributes/multipart.rs',
        'rust/crates/aws/src/buckets/attributes.rs',
        'rust/crates/aws/src/buckets/batch/document.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/config/document.rs',
        'rust/crates/aws/src/buckets/config/saved.rs',
        'rust/crates/aws/src/buckets/config/tests.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/copy.rs',
        'rust/crates/aws/src/buckets/lifecycle/lexical.rs',
        'rust/crates/aws/src/buckets/lifecycle/document.rs',
        'rust/crates/aws/src/buckets/lifecycle/sweep.rs',
        'rust/crates/aws/src/buckets/lifecycle/tests.rs',
        'rust/crates/aws/src/buckets/lifecycle.rs',
        'rust/crates/aws/src/buckets/listing/cursor.rs',
        'rust/crates/aws/src/buckets/listing/response.rs',
        'rust/crates/aws/src/buckets/listing/tests.rs',
        'rust/crates/aws/src/buckets/listing.rs',
        'rust/crates/aws/src/buckets/multipart/completion.rs',
        'rust/crates/aws/src/buckets/multipart/listing.rs',
        'rust/crates/aws/src/buckets/multipart/state.rs',
        'rust/crates/aws/src/buckets/multipart/tests.rs',
        'rust/crates/aws/src/buckets/multipart.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/public_access/audit.rs',
        'rust/crates/aws/src/buckets/public_access/tests.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/tests.rs',
        'rust/crates/aws/src/buckets/versioning/listing.rs',
        'rust/crates/aws/src/buckets/versioning/tests.rs',
        'rust/crates/aws/src/buckets/versioning.rs',
        'rust/crates/aws/src/buckets/versions/tests.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/buckets/xml/tests.rs',
        'rust/crates/rules/src/buckets/attributes.rs',
        'rust/crates/rules/src/buckets/batch.rs',
        'rust/crates/rules/src/buckets/config/tests.rs',
        'rust/crates/rules/src/buckets/config/unicode.rs',
        'rust/crates/rules/src/buckets/config.rs',
        'rust/crates/rules/src/buckets/copy.rs',
        'rust/crates/rules/src/buckets/lifecycle.rs',
        'rust/crates/rules/src/buckets/listing.rs',
        'rust/crates/rules/src/buckets/multipart/checksum.rs',
        'rust/crates/rules/src/buckets/multipart.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/buckets/public_access.rs',
        'rust/crates/rules/src/buckets/versioning.rs',
        'rust/crates/rules/src/buckets/versions.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/buckets/attributes/checksum.rs',
        'rust/crates/aws/src/buckets/attributes/mime.rs',
        'rust/crates/aws/src/buckets/attributes/multipart.rs',
        'rust/crates/aws/src/buckets/attributes.rs',
        'rust/crates/aws/src/buckets/batch/document.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/config/document.rs',
        'rust/crates/aws/src/buckets/config/saved.rs',
        'rust/crates/aws/src/buckets/config/tests.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/copy.rs',
        'rust/crates/aws/src/buckets/lifecycle/lexical.rs',
        'rust/crates/aws/src/buckets/lifecycle/document.rs',
        'rust/crates/aws/src/buckets/lifecycle/sweep.rs',
        'rust/crates/aws/src/buckets/lifecycle/tests.rs',
        'rust/crates/aws/src/buckets/lifecycle.rs',
        'rust/crates/aws/src/buckets/listing/cursor.rs',
        'rust/crates/aws/src/buckets/listing/response.rs',
        'rust/crates/aws/src/buckets/listing/tests.rs',
        'rust/crates/aws/src/buckets/listing.rs',
        'rust/crates/aws/src/buckets/multipart/completion.rs',
        'rust/crates/aws/src/buckets/multipart/listing.rs',
        'rust/crates/aws/src/buckets/multipart/state.rs',
        'rust/crates/aws/src/buckets/multipart/tests.rs',
        'rust/crates/aws/src/buckets/multipart.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/public_access/audit.rs',
        'rust/crates/aws/src/buckets/public_access/tests.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/tests.rs',
        'rust/crates/aws/src/buckets/versioning/listing.rs',
        'rust/crates/aws/src/buckets/versioning/tests.rs',
        'rust/crates/aws/src/buckets/versioning.rs',
        'rust/crates/aws/src/buckets/versions/tests.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/buckets/xml/tests.rs',
        'rust/crates/rules/src/buckets/attributes.rs',
        'rust/crates/rules/src/buckets/batch.rs',
        'rust/crates/rules/src/buckets/config/tests.rs',
        'rust/crates/rules/src/buckets/config/unicode.rs',
        'rust/crates/rules/src/buckets/config.rs',
        'rust/crates/rules/src/buckets/copy.rs',
        'rust/crates/rules/src/buckets/lifecycle.rs',
        'rust/crates/rules/src/buckets/listing.rs',
        'rust/crates/rules/src/buckets/multipart/checksum.rs',
        'rust/crates/rules/src/buckets/multipart.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/buckets/public_access.rs',
        'rust/crates/rules/src/buckets/versioning.rs',
        'rust/crates/rules/src/buckets/versions.rs',
    })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'cmd/simulator/local_sdk.go' in _scope:
        _scope.update({
            'rust/crates/cli/src/profile.rs',
        })
if 'NativeIAMOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['NativeIAMOwnership'].update({
        'rust/crates/aws/src/roles.rs',
        'rust/crates/rules/src/roles.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/roles/http.rs',
        'rust/crates/aws/src/roles/http.rs',
        'rust/crates/aws/src/roles/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/xml.rs',
    })
if 'IAMAccessKeyMetadata' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMAccessKeyMetadata'].update({
        'rust/crates/aws/src/roles/users.rs',
        'rust/crates/rules/src/roles/users.rs',
        'rust/crates/aws/src/roles/tests.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/rules/src/roles.rs',
        'rust/crates/rules/src/roles/http.rs',
        'rust/crates/aws/src/roles/http.rs',
        'rust/crates/aws/src/parameters/audit.rs',
        'rust/crates/aws/src/roles/xml.rs',
    })
if 'CloudTrailEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudTrailEventHistory'].update({
        'rust/crates/aws/src/roles/users.rs',
        'rust/crates/rules/src/roles/users.rs',
        'rust/crates/aws/src/roles/tests.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/rules/src/roles.rs',
        'rust/crates/rules/src/roles/http.rs',
        'rust/crates/aws/src/roles/http.rs',
        'rust/crates/aws/src/parameters/audit.rs',
        'rust/crates/aws/src/roles/xml.rs',
    })
if 'IAMInstanceProfiles' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMInstanceProfiles'].update({
        'rust/crates/aws/src/roles.rs',
        'rust/crates/rules/src/roles.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/roles/http.rs',
        'rust/crates/aws/src/roles/http.rs',
        'rust/crates/aws/src/roles/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/xml.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/rules/src/roles/profiles.rs',
    })
if 'SSMDocumentState' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SSMDocumentState'].update({
        'rust/crates/aws/src/documents.rs',
        'rust/crates/rules/src/documents.rs',
        'rust/crates/aws/src/documents/state.rs',
        'rust/crates/aws/src/documents/strict.rs',
        'rust/crates/aws/src/documents/tests.rs',
    })
if 'SSMDocumentVersionPage' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SSMDocumentVersionPage'].update({
        'rust/crates/aws/src/documents.rs',
        'rust/crates/rules/src/documents.rs',
        'rust/crates/aws/src/documents/state.rs',
        'rust/crates/aws/src/documents/strict.rs',
        'rust/crates/aws/src/documents/tests.rs',
    })
if 'IAMManagedPolicies' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMManagedPolicies'].update({
        'rust/crates/aws/src/roles.rs',
        'rust/crates/rules/src/roles.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/roles/http.rs',
        'rust/crates/aws/src/roles/http.rs',
        'rust/crates/aws/src/roles/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/xml.rs',
        'rust/crates/aws/src/roles/policies.rs',
        'rust/crates/rules/src/roles/policies.rs',
        'rust/crates/rules/src/roles/policy_store.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
        'rust/crates/aws/src/roles/store/policies/attachments.rs',
        'rust/crates/aws/src/roles/store/policies/tests.rs',
    })
if 'IAMBuiltinPinTransaction' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMBuiltinPinTransaction'].update({
        'rust/crates/aws/src/roles.rs',
        'rust/crates/rules/src/roles.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/roles/http.rs',
        'rust/crates/aws/src/roles/http.rs',
        'rust/crates/aws/src/roles/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/xml.rs',
        'rust/crates/aws/src/roles/policies.rs',
        'rust/crates/rules/src/roles/policies.rs',
        'rust/crates/rules/src/roles/policy_store.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
        'rust/crates/aws/src/roles/store/policies/attachments.rs',
        'rust/crates/aws/src/roles/store/policies/tests.rs',
    })
if 'STSSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['STSSessionLifecycle'].update({
        'rust/crates/aws/src/roles.rs',
        'rust/crates/rules/src/roles.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/roles/http.rs',
        'rust/crates/aws/src/roles/http.rs',
        'rust/crates/aws/src/roles/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/xml.rs',
    })
if 'SSMParameterState' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SSMParameterState'].update({
        'rust/crates/aws/src/parameters.rs',
        'rust/crates/rules/src/parameters.rs',
        'rust/crates/aws/src/parameters/audit.rs',
        'rust/crates/aws/src/parameters/secure.rs',
        'rust/crates/aws/src/parameters/tests.rs',
        'rust/crates/aws/src/parameters/wire.rs',
    })
if 'SSMBatchDeletion' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SSMBatchDeletion'].update({
        'rust/crates/aws/src/parameters.rs',
        'rust/crates/rules/src/parameters.rs',
        'rust/crates/aws/src/parameters/audit.rs',
        'rust/crates/aws/src/parameters/secure.rs',
        'rust/crates/aws/src/parameters/tests.rs',
        'rust/crates/aws/src/parameters/wire.rs',
    })
if 'SSMSecureString' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SSMSecureString'].update({
        'rust/crates/aws/src/parameters.rs',
        'rust/crates/rules/src/parameters.rs',
        'rust/crates/aws/src/parameters/audit.rs',
        'rust/crates/aws/src/parameters/secure.rs',
        'rust/crates/aws/src/parameters/tests.rs',
        'rust/crates/aws/src/parameters/wire.rs',
    })
if 'ConsoleHandoff' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ConsoleHandoff'].update({
        'rust/crates/aws/src/parameters.rs',
        'rust/crates/rules/src/parameters.rs',
        'rust/crates/aws/src/parameters/audit.rs',
        'rust/crates/aws/src/parameters/secure.rs',
        'rust/crates/aws/src/parameters/tests.rs',
        'rust/crates/aws/src/parameters/wire.rs',
    })
if 'CloudTrailEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudTrailEventHistory'].update({
        'rust/crates/aws/src/parameters.rs',
        'rust/crates/rules/src/parameters.rs',
        'rust/crates/aws/src/parameters/audit.rs',
        'rust/crates/aws/src/parameters/secure.rs',
        'rust/crates/aws/src/parameters/tests.rs',
        'rust/crates/aws/src/parameters/wire.rs',
    })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/sakura/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/scope.rs',
        })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/partners/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/scope.rs',
        })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/cli/src/startup.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/startup.rs',
            'rust/crates/rules/src/scope.rs',
            'rust/crates/cli/src/startup/validation.rs',
        })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/aws/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/aws.rs',
            'rust/crates/rules/src/aws/repost.rs',
        })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/aws/src/iam.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/aws/iam.rs',
        })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/gcp/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/gcp.rs',
        })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/azure/src/schema.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/azure.rs',
        })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/rules/src/policy/validate.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/policy/printable.rs',
        })
if 'ObjectStore' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ObjectStore'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/state.rs',
        'rust/crates/aws/src/buckets/tests.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/buckets/xml/tests.rs',
    })
if 'ConsoleHandoff' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ConsoleHandoff'].update({
        'rust/crates/simulator/src/access/terminal.rs',
        'rust/crates/rules/src/terminal.rs',
    })
if 'ParticipantSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ParticipantSessionLifecycle'].update({
        'rust/crates/simulator/src/access/terminal.rs',
        'rust/crates/rules/src/terminal.rs',
    })
if 'STSSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['STSSessionLifecycle'].update({
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/aws/src/query.rs',
    })
if 'ParticipantSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ParticipantSessionLifecycle'].update({
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/rules/src/sdk.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/rules/src/sdk.rs',
    })
if 'ProviderPath' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ProviderPath'].update({
        'rust/crates/rules/src/management.rs',
        'rust/crates/simulator/src/management.rs',
    })
if 'ConnectDecisions' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ConnectDecisions'].update({
        'rust/crates/rules/src/local.rs',
        'rust/crates/wire/src/local.rs',
    })
if 'HealthAppointments' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['HealthAppointments'].update({
        'rust/crates/rules/src/local.rs',
        'rust/crates/wire/src/local.rs',
    })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/wire/src/websocket.rs' in _scope:
        _scope.update({
            'rust/crates/rules/src/local.rs',
        })
if 'ProviderPath' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ProviderPath'].update({
        'rust/crates/simulator/src/registry.rs',
        'rust/crates/rules/src/registry.rs',
    })
if 'NativeIAMOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['NativeIAMOwnership'].update({
        'rust/crates/rules/src/identity.rs',
        'rust/crates/aws/src/identity.rs',
        'rust/crates/simulator/src/identity.rs',
        'rust/crates/rules/src/identity_api.rs',
    })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'rust/crates/wire/src/websocket.rs' in _scope:
        _scope.update({
            'rust/crates/wire/src/local.rs',
            'rust/crates/wire/src/lib.rs',
            'rust/crates/wire/src/local/media.rs',
            'rust/crates/wire/src/local/tests.rs',
            'rust/crates/wire/src/local/unicode.rs',
        })
for _scope in REQUIRED_SOURCE_SCOPES.values():
    if 'internal/aws/s3.go' in _scope:
        _scope.update({
            'rust/crates/aws/src/buckets.rs',
            'rust/crates/rules/src/buckets.rs',
            'rust/crates/aws/src/buckets/objects.rs',
            'rust/crates/rules/src/buckets/objects.rs',
            'rust/crates/aws/src/buckets/xml.rs',
        })
if 'CostExplorerMeasuredQueries' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CostExplorerMeasuredQueries'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/rules/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/config/saved.rs',
        'rust/crates/aws/src/buckets/config/document.rs',
        'rust/crates/rules/src/buckets/config/unicode.rs',
    })
if 'CloudTrailEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudTrailEventHistory'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/rules/src/buckets.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/rules/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/public_access/audit.rs',
    })
if 'S3Versions' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3Versions'].update({
        'rust/crates/cli/src/server.rs',
        'rust/crates/simulator/src/ingress.rs',
        'rust/crates/aws/src/buckets/state.rs',
    })
if 'S3MultipartState' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3MultipartState'].update({
        'rust/crates/cli/src/server.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# Local signed S3 request handling, including live role revalidation.
if 'ObjectStore' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ObjectStore'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })
if 'S3Versions' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3Versions'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })
if 'NativeIAMOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['NativeIAMOwnership'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })
if 'STSSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['STSSessionLifecycle'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })
if 'S3MultipartState' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3MultipartState'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })
if 'ParticipantSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ParticipantSessionLifecycle'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })
if 'DelegatedRoleRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DelegatedRoleRouting'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/aws/src/sdk/s3/tests.rs',
        'rust/crates/aws/src/sdk/s3.rs',
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/rules/src/sdk/s3.rs',
        'rust/crates/rules/src/sdk/s3/target.rs',
        'rust/crates/simulator/src/access.rs',
    })

# Standalone SSM request routing and retained state.
if 'ObjectStore' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ObjectStore'].update({
        'rust/crates/aws/build.rs',
        'rust/crates/aws/build/capabilities.rs',
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'ConsoleHandoff' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ConsoleHandoff'].update({
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/aws/src/ssm.rs',
        'rust/crates/rules/src/ssm.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SSMDurableCommands' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SSMDurableCommands'].update({
        'rust/crates/aws/src/ssm.rs',
        'rust/crates/rules/src/ssm.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SSMDocumentState' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SSMDocumentState'].update({
        'rust/crates/aws/src/documents.rs',
        'rust/crates/aws/src/documents/strict.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CanonicalVMComposition' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CanonicalVMComposition'].update({
        'rust/crates/aws/build.rs',
        'rust/crates/aws/build/capabilities.rs',
        'rust/crates/aws/src/documents.rs',
        'rust/crates/aws/src/ssm.rs',
        'rust/crates/rules/src/ssm.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'NativeCommandIssuer' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['NativeCommandIssuer'].update({
        'rust/crates/aws/src/ssm.rs',
        'rust/crates/rules/src/ssm.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'ParticipantSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ParticipantSessionLifecycle'].update({
        'rust/crates/aws/src/sdk/sessions.rs',
        'rust/crates/aws/src/ssm.rs',
        'rust/crates/aws/src/ssm/state.rs',
        'rust/crates/aws/src/ssm/state/tests.rs',
        'rust/crates/rules/src/ssm.rs',
        'rust/crates/rules/src/ssm/state.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SSMInventorySnapshots' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SSMInventorySnapshots'].update({
        'rust/crates/aws/src/documents.rs',
        'rust/crates/aws/src/documents/strict.rs',
        'rust/crates/aws/src/inventory.rs',
        'rust/crates/aws/src/inventory/state.rs',
        'rust/crates/aws/src/inventory/tests.rs',
        'rust/crates/aws/src/inventory/wire.rs',
        'rust/crates/aws/src/ssm.rs',
        'rust/crates/rules/src/inventory.rs',
        'rust/crates/rules/src/ssm.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/build.rs',
        'rust/crates/aws/build/capabilities.rs',
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/inventory.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/parameters/wire.rs',
        'rust/crates/aws/src/ssm.rs',
        'rust/crates/rules/src/inventory.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/ssm.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# CloudFormation request admission, evaluation and atomic resource state.
if 'ObjectStore' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ObjectStore'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/state.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/events.rs',
        'rust/crates/aws/src/cfn/events/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/yaml.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/conditions.rs',
        'rust/crates/rules/src/cfn/conditions/links.rs',
        'rust/crates/rules/src/cfn/conditions/predicates.rs',
        'rust/crates/rules/src/cfn/conditions/tests.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/dependencies.rs',
        'rust/crates/rules/src/cfn/events.rs',
        'rust/crates/rules/src/cfn/intrinsics.rs',
        'rust/crates/rules/src/cfn/parameters.rs',
        'rust/crates/rules/src/cfn/parameters/decimal.rs',
        'rust/crates/rules/src/cfn/parameters/pattern.rs',
        'rust/crates/rules/src/cfn/parameters/tests.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/cfn/resolve.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/rules/src/cfn/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'S3Versions' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3Versions'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/state.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'NativeIAMOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['NativeIAMOwnership'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNConditionAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNConditionAdmission'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/events.rs',
        'rust/crates/aws/src/cfn/events/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/yaml.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/conditions.rs',
        'rust/crates/rules/src/cfn/conditions/links.rs',
        'rust/crates/rules/src/cfn/conditions/predicates.rs',
        'rust/crates/rules/src/cfn/conditions/tests.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/dependencies.rs',
        'rust/crates/rules/src/cfn/events.rs',
        'rust/crates/rules/src/cfn/intrinsics.rs',
        'rust/crates/rules/src/cfn/parameters.rs',
        'rust/crates/rules/src/cfn/parameters/decimal.rs',
        'rust/crates/rules/src/cfn/parameters/pattern.rs',
        'rust/crates/rules/src/cfn/parameters/tests.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/cfn/resolve.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/rules/src/cfn/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNFinalCleanupACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNFinalCleanupACK'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/events.rs',
        'rust/crates/aws/src/cfn/events/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/yaml.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/conditions.rs',
        'rust/crates/rules/src/cfn/conditions/links.rs',
        'rust/crates/rules/src/cfn/conditions/predicates.rs',
        'rust/crates/rules/src/cfn/conditions/tests.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/dependencies.rs',
        'rust/crates/rules/src/cfn/events.rs',
        'rust/crates/rules/src/cfn/intrinsics.rs',
        'rust/crates/rules/src/cfn/parameters.rs',
        'rust/crates/rules/src/cfn/parameters/decimal.rs',
        'rust/crates/rules/src/cfn/parameters/pattern.rs',
        'rust/crates/rules/src/cfn/parameters/tests.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/cfn/resolve.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/rules/src/cfn/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNConditionMemoDepth' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNConditionMemoDepth'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/events.rs',
        'rust/crates/aws/src/cfn/events/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/yaml.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/conditions.rs',
        'rust/crates/rules/src/cfn/conditions/links.rs',
        'rust/crates/rules/src/cfn/conditions/predicates.rs',
        'rust/crates/rules/src/cfn/conditions/tests.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/dependencies.rs',
        'rust/crates/rules/src/cfn/events.rs',
        'rust/crates/rules/src/cfn/intrinsics.rs',
        'rust/crates/rules/src/cfn/parameters.rs',
        'rust/crates/rules/src/cfn/parameters/decimal.rs',
        'rust/crates/rules/src/cfn/parameters/pattern.rs',
        'rust/crates/rules/src/cfn/parameters/tests.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/cfn/resolve.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/rules/src/cfn/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNPhysicalResourceACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNPhysicalResourceACK'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/events.rs',
        'rust/crates/aws/src/cfn/events/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/yaml.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/conditions.rs',
        'rust/crates/rules/src/cfn/conditions/links.rs',
        'rust/crates/rules/src/cfn/conditions/predicates.rs',
        'rust/crates/rules/src/cfn/conditions/tests.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/dependencies.rs',
        'rust/crates/rules/src/cfn/events.rs',
        'rust/crates/rules/src/cfn/intrinsics.rs',
        'rust/crates/rules/src/cfn/parameters.rs',
        'rust/crates/rules/src/cfn/parameters/decimal.rs',
        'rust/crates/rules/src/cfn/parameters/pattern.rs',
        'rust/crates/rules/src/cfn/parameters/tests.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/cfn/resolve.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/rules/src/cfn/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'STSSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['STSSessionLifecycle'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNEventHistory'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/events.rs',
        'rust/crates/aws/src/cfn/events/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/yaml.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/conditions.rs',
        'rust/crates/rules/src/cfn/conditions/links.rs',
        'rust/crates/rules/src/cfn/conditions/predicates.rs',
        'rust/crates/rules/src/cfn/conditions/tests.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/dependencies.rs',
        'rust/crates/rules/src/cfn/events.rs',
        'rust/crates/rules/src/cfn/intrinsics.rs',
        'rust/crates/rules/src/cfn/parameters.rs',
        'rust/crates/rules/src/cfn/parameters/decimal.rs',
        'rust/crates/rules/src/cfn/parameters/pattern.rs',
        'rust/crates/rules/src/cfn/parameters/tests.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/cfn/resolve.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/rules/src/cfn/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNParameterSnapshot' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNParameterSnapshot'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/events.rs',
        'rust/crates/aws/src/cfn/events/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/yaml.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/conditions.rs',
        'rust/crates/rules/src/cfn/conditions/links.rs',
        'rust/crates/rules/src/cfn/conditions/predicates.rs',
        'rust/crates/rules/src/cfn/conditions/tests.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/dependencies.rs',
        'rust/crates/rules/src/cfn/events.rs',
        'rust/crates/rules/src/cfn/intrinsics.rs',
        'rust/crates/rules/src/cfn/parameters.rs',
        'rust/crates/rules/src/cfn/parameters/decimal.rs',
        'rust/crates/rules/src/cfn/parameters/pattern.rs',
        'rust/crates/rules/src/cfn/parameters/tests.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/cfn/resolve.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/rules/src/cfn/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'S3MultipartState' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3MultipartState'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/config.rs',
        'rust/crates/aws/src/buckets/public_access.rs',
        'rust/crates/aws/src/buckets/state.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNNativeIAMTransaction' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNNativeIAMTransaction'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNParameterRuleAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNParameterRuleAdmission'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/events.rs',
        'rust/crates/aws/src/cfn/events/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/yaml.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/conditions.rs',
        'rust/crates/rules/src/cfn/conditions/links.rs',
        'rust/crates/rules/src/cfn/conditions/predicates.rs',
        'rust/crates/rules/src/cfn/conditions/tests.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/dependencies.rs',
        'rust/crates/rules/src/cfn/events.rs',
        'rust/crates/rules/src/cfn/intrinsics.rs',
        'rust/crates/rules/src/cfn/parameters.rs',
        'rust/crates/rules/src/cfn/parameters/decimal.rs',
        'rust/crates/rules/src/cfn/parameters/pattern.rs',
        'rust/crates/rules/src/cfn/parameters/tests.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/cfn/resolve.rs',
        'rust/crates/rules/src/cfn/s3.rs',
        'rust/crates/rules/src/cfn/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNWAFBinding' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNWAFBinding'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCallbackLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCallbackLifecycle'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'DelegatedRoleRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DelegatedRoleRouting'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/xml.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/query.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCustomResourceStack' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCustomResourceStack'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'StackIngressRevocation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackIngressRevocation'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# Native IAM generation ownership in CloudFormation transactions.
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })
if 'NativeIAMOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['NativeIAMOwnership'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })
if 'IAMManagedPolicies' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMManagedPolicies'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })
if 'CFNFinalCleanupACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNFinalCleanupACK'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })
if 'CFNPhysicalResourceACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNPhysicalResourceACK'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })
if 'IAMInstanceProfiles' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMInstanceProfiles'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })
if 'CFNNativeIAMTransaction' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNNativeIAMTransaction'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })
if 'IAMBuiltinPinTransaction' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMBuiltinPinTransaction'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/iam.rs',
        'rust/crates/aws/src/cfn/iam_compile.rs',
        'rust/crates/aws/src/cfn/iam_compile/role.rs',
        'rust/crates/aws/src/cfn/iam_compile/tests.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/roles.rs',
        'rust/crates/aws/src/roles/cfn.rs',
        'rust/crates/aws/src/roles/cfn/fingerprint.rs',
        'rust/crates/aws/src/roles/cfn/tests.rs',
        'rust/crates/aws/src/roles/document.rs',
        'rust/crates/aws/src/roles/profiles.rs',
        'rust/crates/aws/src/roles/profiles/state.rs',
        'rust/crates/aws/src/roles/store.rs',
        'rust/crates/aws/src/roles/store/managed.rs',
        'rust/crates/aws/src/roles/store/policies.rs',
    })

# CloudWatch Logs and stack resource ownership.
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/logs.rs',
        'rust/crates/aws/src/cfn/logs/tests.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/logs/store.rs',
        'rust/crates/aws/src/logs/store/tests.rs',
        'rust/crates/rules/src/logs/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CloudWatchLogsLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudWatchLogsLifecycle'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/logs.rs',
        'rust/crates/aws/src/cfn/logs/tests.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs.rs',
        'rust/crates/aws/src/logs/input.rs',
        'rust/crates/aws/src/logs/query.rs',
        'rust/crates/aws/src/logs/query/cursor.rs',
        'rust/crates/aws/src/logs/query/events.rs',
        'rust/crates/aws/src/logs/query/tests.rs',
        'rust/crates/aws/src/logs/store.rs',
        'rust/crates/aws/src/logs/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/rules/src/logs/query.rs',
        'rust/crates/rules/src/logs/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNFinalCleanupACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNFinalCleanupACK'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/logs.rs',
        'rust/crates/aws/src/cfn/logs/tests.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/logs/store.rs',
        'rust/crates/aws/src/logs/store/tests.rs',
        'rust/crates/rules/src/logs/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNPhysicalResourceACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNPhysicalResourceACK'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/logs.rs',
        'rust/crates/aws/src/cfn/logs/tests.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/logs/store.rs',
        'rust/crates/aws/src/logs/store/tests.rs',
        'rust/crates/rules/src/logs/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/cfn/logs.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs.rs',
        'rust/crates/aws/src/logs/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# Native Python invocation and bounded capability exchange.
if 'CatalogResourceLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CatalogResourceLifecycle'].update({
        'rust/crates/python/src/native.rs',
        'rust/crates/python/src/native/run.rs',
        'rust/crates/python/src/package.rs',
        'rust/crates/python/src/package/server.rs',
        'rust/crates/python/src/package/tests.rs',
    })
if 'LambdaLogTailDisclosure' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaLogTailDisclosure'].update({
        'rust/crates/python/src/exchange.rs',
        'rust/crates/python/src/lib.rs',
        'rust/crates/python/src/native.rs',
        'rust/crates/python/src/native/run.rs',
        'rust/crates/python/src/package.rs',
        'rust/crates/python/src/package/server.rs',
        'rust/crates/python/src/package/tests.rs',
        'rust/crates/python/src/wasi.rs',
    })
if 'LambdaExecutionRoleBridge' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaExecutionRoleBridge'].update({
        'rust/crates/python/src/exchange.rs',
        'rust/crates/python/src/lib.rs',
        'rust/crates/python/src/native.rs',
        'rust/crates/python/src/native/run.rs',
        'rust/crates/python/src/package.rs',
        'rust/crates/python/src/package/server.rs',
        'rust/crates/python/src/package/tests.rs',
        'rust/crates/python/src/wasi.rs',
    })
if 'LambdaSourceEdit' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaSourceEdit'].update({
        'rust/crates/python/src/package.rs',
        'rust/crates/python/src/package/server.rs',
        'rust/crates/python/src/package/tests.rs',
    })

# Lambda admission, execution role, logs and native resource state.
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/source.rs',
        'rust/crates/aws/src/lambda/source/archive.rs',
        'rust/crates/aws/src/lambda/source/deflate.rs',
        'rust/crates/aws/src/lambda/source/tests.rs',
        'rust/crates/aws/src/lambda/source/wire.rs',
        'rust/crates/aws/src/lambda/store.rs',
        'rust/crates/aws/src/lambda/store/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'NativeIAMOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['NativeIAMOwnership'].update({
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/bridge/bucket.rs',
        'rust/crates/aws/src/lambda/bridge/object.rs',
        'rust/crates/aws/src/lambda/bridge/tests.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/policy/sources.rs',
        'rust/crates/aws/src/lambda/policy/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CloudWatchLogsLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudWatchLogsLifecycle'].update({
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/store.rs',
        'rust/crates/aws/src/lambda/store/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/logs.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/logs/store.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/logs/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNFinalCleanupACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNFinalCleanupACK'].update({
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/source.rs',
        'rust/crates/aws/src/lambda/source/archive.rs',
        'rust/crates/aws/src/lambda/source/deflate.rs',
        'rust/crates/aws/src/lambda/source/tests.rs',
        'rust/crates/aws/src/lambda/source/wire.rs',
        'rust/crates/aws/src/lambda/store.rs',
        'rust/crates/aws/src/lambda/store/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNPhysicalResourceACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNPhysicalResourceACK'].update({
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/source.rs',
        'rust/crates/aws/src/lambda/source/archive.rs',
        'rust/crates/aws/src/lambda/source/deflate.rs',
        'rust/crates/aws/src/lambda/source/tests.rs',
        'rust/crates/aws/src/lambda/source/wire.rs',
        'rust/crates/aws/src/lambda/store.rs',
        'rust/crates/aws/src/lambda/store/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'STSSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['STSSessionLifecycle'].update({
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/bridge/bucket.rs',
        'rust/crates/aws/src/lambda/bridge/object.rs',
        'rust/crates/aws/src/lambda/bridge/tests.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/policy/sources.rs',
        'rust/crates/aws/src/lambda/policy/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'LambdaLogTailDisclosure' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaLogTailDisclosure'].update({
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/audit.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/bridge/bucket.rs',
        'rust/crates/aws/src/lambda/bridge/object.rs',
        'rust/crates/aws/src/lambda/bridge/tests.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/policy/sources.rs',
        'rust/crates/aws/src/lambda/policy/tests.rs',
        'rust/crates/aws/src/lambda/source.rs',
        'rust/crates/aws/src/lambda/source/archive.rs',
        'rust/crates/aws/src/lambda/source/deflate.rs',
        'rust/crates/aws/src/lambda/source/tests.rs',
        'rust/crates/aws/src/lambda/source/wire.rs',
        'rust/crates/aws/src/lambda/store.rs',
        'rust/crates/aws/src/lambda/store/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/logs/store.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/logs/store.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/bridge/bucket.rs',
        'rust/crates/aws/src/lambda/bridge/object.rs',
        'rust/crates/aws/src/lambda/bridge/tests.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/policy/sources.rs',
        'rust/crates/aws/src/lambda/policy/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'LambdaExecutionRoleBridge' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaExecutionRoleBridge'].update({
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/audit.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/bridge/bucket.rs',
        'rust/crates/aws/src/lambda/bridge/object.rs',
        'rust/crates/aws/src/lambda/bridge/tests.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/policy/sources.rs',
        'rust/crates/aws/src/lambda/policy/tests.rs',
        'rust/crates/aws/src/lambda/source.rs',
        'rust/crates/aws/src/lambda/source/archive.rs',
        'rust/crates/aws/src/lambda/source/deflate.rs',
        'rust/crates/aws/src/lambda/source/tests.rs',
        'rust/crates/aws/src/lambda/source/wire.rs',
        'rust/crates/aws/src/lambda/store.rs',
        'rust/crates/aws/src/lambda/store/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/logs/store.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/logs/store.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'LambdaSourceEdit' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaSourceEdit'].update({
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/audit.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/bridge/bucket.rs',
        'rust/crates/aws/src/lambda/bridge/object.rs',
        'rust/crates/aws/src/lambda/bridge/tests.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/policy/sources.rs',
        'rust/crates/aws/src/lambda/policy/tests.rs',
        'rust/crates/aws/src/lambda/source.rs',
        'rust/crates/aws/src/lambda/source/archive.rs',
        'rust/crates/aws/src/lambda/source/deflate.rs',
        'rust/crates/aws/src/lambda/source/tests.rs',
        'rust/crates/aws/src/lambda/source/wire.rs',
        'rust/crates/aws/src/lambda/store.rs',
        'rust/crates/aws/src/lambda/store/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/logs/store.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/buckets/objects.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/logs/store.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/bridge/bucket.rs',
        'rust/crates/aws/src/lambda/bridge/object.rs',
        'rust/crates/aws/src/lambda/bridge/tests.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/policy/sources.rs',
        'rust/crates/aws/src/lambda/policy/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'DelegatedRoleRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DelegatedRoleRouting'].update({
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/bridge/bucket.rs',
        'rust/crates/aws/src/lambda/bridge/object.rs',
        'rust/crates/aws/src/lambda/bridge/tests.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/policy/sources.rs',
        'rust/crates/aws/src/lambda/policy/tests.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/aws/src/lambda/url/tests.rs',
        'rust/crates/aws/src/lambda/url/visit.rs',
        'rust/crates/aws/src/lambda/url/visit/event.rs',
        'rust/crates/aws/src/lambda/url/visit/response.rs',
        'rust/crates/aws/src/lambda/url/visit/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/sdk.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/rules/src/roles/trust.rs',
        'rust/crates/rules/src/sdk.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CloudTrailEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudTrailEventHistory'].update({
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/audit.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/source.rs',
        'rust/crates/aws/src/lambda/source/archive.rs',
        'rust/crates/aws/src/lambda/source/deflate.rs',
        'rust/crates/aws/src/lambda/source/tests.rs',
        'rust/crates/aws/src/lambda/source/wire.rs',
        'rust/crates/aws/src/logs/lambda.rs',
        'rust/crates/aws/src/parameters/audit.rs',
        'rust/crates/rules/src/lambda.rs',
        'rust/crates/rules/src/logs/lambda.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCustomResourceStack' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCustomResourceStack'].update({
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/deploy.rs',
        'rust/crates/aws/src/lambda/source.rs',
        'rust/crates/aws/src/lambda/source/archive.rs',
        'rust/crates/aws/src/lambda/source/deflate.rs',
        'rust/crates/aws/src/lambda/source/tests.rs',
        'rust/crates/aws/src/lambda/source/wire.rs',
        'rust/crates/aws/src/lambda/store.rs',
        'rust/crates/aws/src/lambda/store/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CloudWatchLogsLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudWatchLogsLifecycle'].add('rust/crates/aws/src/lambda/capabilities.json')
if 'LambdaLogTailDisclosure' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaLogTailDisclosure'].add('rust/crates/aws/src/lambda/capabilities.json')
if 'LambdaExecutionRoleBridge' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaExecutionRoleBridge'].add('rust/crates/aws/src/lambda/capabilities.json')
if 'LambdaSourceEdit' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaSourceEdit'].add('rust/crates/aws/src/lambda/capabilities.json')
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].add('rust/crates/aws/src/lambda/capabilities.json')

# Custom resource callbacks, execution role writes and deferred outputs.
if 'ObjectStore' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ObjectStore'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'S3Versions' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3Versions'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CloudWatchLogsLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudWatchLogsLifecycle'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNConditionAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNConditionAdmission'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNFinalCleanupACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNFinalCleanupACK'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNPhysicalResourceACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNPhysicalResourceACK'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNEventHistory'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNParameterSnapshot' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNParameterSnapshot'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'S3MultipartState' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['S3MultipartState'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'LambdaLogTailDisclosure' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaLogTailDisclosure'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNNativeIAMTransaction' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNNativeIAMTransaction'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'LambdaExecutionRoleBridge' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaExecutionRoleBridge'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCallbackLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCallbackLifecycle'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCustomResourceStack' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCustomResourceStack'].update({
        'rust/crates/aws/src/buckets.rs',
        'rust/crates/aws/src/buckets/batch.rs',
        'rust/crates/aws/src/buckets/batch/tests.rs',
        'rust/crates/aws/src/buckets/objects.rs',
        'rust/crates/aws/src/buckets/versions.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/cfn/callback/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/custom.rs',
        'rust/crates/aws/src/cfn/custom_s3.rs',
        'rust/crates/aws/src/cfn/custom_s3/tests.rs',
        'rust/crates/aws/src/cfn/driver.rs',
        'rust/crates/aws/src/cfn/driver/request.rs',
        'rust/crates/aws/src/cfn/driver/settle.rs',
        'rust/crates/aws/src/cfn/records.rs',
        'rust/crates/aws/src/cfn/s3.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda/bridge.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/cfn.rs',
        'rust/crates/rules/src/cfn/custom.rs',
        'rust/crates/rules/src/cfn/declarations.rs',
        'rust/crates/rules/src/cfn/plan.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# API Gateway REST v1 resources, stage selection, deployed methods and Lambda proxy calls.
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/apigateway/store.rs',
        'rust/crates/aws/src/apigateway/store/deployments.rs',
        'rust/crates/aws/src/apigateway/store/resources.rs',
        'rust/crates/aws/src/apigateway/store/tests.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'RESTDeploymentSnapshot' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['RESTDeploymentSnapshot'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/guest.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/apigateway/routing/event.rs',
        'rust/crates/aws/src/apigateway/routing/response.rs',
        'rust/crates/aws/src/apigateway/routing/tests.rs',
        'rust/crates/aws/src/apigateway/store.rs',
        'rust/crates/aws/src/apigateway/store/deployments.rs',
        'rust/crates/aws/src/apigateway/store/resources.rs',
        'rust/crates/aws/src/apigateway/store/tests.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/rules/src/apigateway/path.rs',
        'rust/crates/rules/src/apigateway/tests.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'RESTRouteMatching' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['RESTRouteMatching'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/guest.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/apigateway/routing/event.rs',
        'rust/crates/aws/src/apigateway/routing/response.rs',
        'rust/crates/aws/src/apigateway/routing/tests.rs',
        'rust/crates/aws/src/apigateway/store.rs',
        'rust/crates/aws/src/apigateway/store/deployments.rs',
        'rust/crates/aws/src/apigateway/store/resources.rs',
        'rust/crates/aws/src/apigateway/store/tests.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/rules/src/apigateway/path.rs',
        'rust/crates/rules/src/apigateway/tests.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'RESTProxyEventBoundary' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['RESTProxyEventBoundary'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/guest.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/apigateway/routing/event.rs',
        'rust/crates/aws/src/apigateway/routing/response.rs',
        'rust/crates/aws/src/apigateway/routing/tests.rs',
        'rust/crates/aws/src/apigateway/store.rs',
        'rust/crates/aws/src/apigateway/store/deployments.rs',
        'rust/crates/aws/src/apigateway/store/resources.rs',
        'rust/crates/aws/src/apigateway/store/tests.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/rules/src/apigateway/path.rs',
        'rust/crates/rules/src/apigateway/tests.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'STSSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['STSSessionLifecycle'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'WAFRequestEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['WAFRequestEvaluation'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/apigateway/store.rs',
        'rust/crates/aws/src/apigateway/store/deployments.rs',
        'rust/crates/aws/src/apigateway/store/resources.rs',
        'rust/crates/aws/src/apigateway/store/tests.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'LambdaExecutionRoleBridge' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaExecutionRoleBridge'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/guest.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/apigateway/routing/event.rs',
        'rust/crates/aws/src/apigateway/routing/response.rs',
        'rust/crates/aws/src/apigateway/routing/tests.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCallbackLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCallbackLifecycle'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/guest.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/apigateway/routing/event.rs',
        'rust/crates/aws/src/apigateway/routing/response.rs',
        'rust/crates/aws/src/apigateway/routing/tests.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'DelegatedRoleRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DelegatedRoleRouting'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'GatewayMethods' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['GatewayMethods'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/control.rs',
        'rust/crates/aws/src/apigateway/control/input.rs',
        'rust/crates/aws/src/apigateway/control/tests.rs',
        'rust/crates/aws/src/apigateway/guest.rs',
        'rust/crates/aws/src/apigateway/routing.rs',
        'rust/crates/aws/src/apigateway/routing/event.rs',
        'rust/crates/aws/src/apigateway/routing/response.rs',
        'rust/crates/aws/src/apigateway/routing/tests.rs',
        'rust/crates/aws/src/apigateway/store.rs',
        'rust/crates/aws/src/apigateway/store/deployments.rs',
        'rust/crates/aws/src/apigateway/store/resources.rs',
        'rust/crates/aws/src/apigateway/store/tests.rs',
        'rust/crates/aws/src/cfn/callback.rs',
        'rust/crates/aws/src/cfn/callback/exchange.rs',
        'rust/crates/aws/src/cfn/callback/guest.rs',
        'rust/crates/aws/src/lambda/invoke.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/apigateway.rs',
        'rust/crates/rules/src/apigateway/path.rs',
        'rust/crates/rules/src/apigateway/tests.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# Stack-owned REST resources, permissions and function URLs.
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'RESTDeploymentSnapshot' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['RESTDeploymentSnapshot'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'RESTRouteMatching' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['RESTRouteMatching'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'RESTProxyEventBoundary' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['RESTProxyEventBoundary'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNFinalCleanupACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNFinalCleanupACK'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'STSSessionLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['STSSessionLifecycle'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNEventHistory'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'WAFRequestEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['WAFRequestEvaluation'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNNativeIAMTransaction' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNNativeIAMTransaction'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'LambdaExecutionRoleBridge' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['LambdaExecutionRoleBridge'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNWAFBinding' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNWAFBinding'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCallbackLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCallbackLifecycle'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'DelegatedRoleRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DelegatedRoleRouting'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCustomResourceStack' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCustomResourceStack'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'GatewayMethods' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['GatewayMethods'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/apigateway/capabilities.json',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/api.rs',
        'rust/crates/aws/src/cfn/api/compile.rs',
        'rust/crates/aws/src/cfn/api/fingerprint.rs',
        'rust/crates/aws/src/cfn/api/native.rs',
        'rust/crates/aws/src/cfn/api/tests.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/lambda.rs',
        'rust/crates/aws/src/lambda/policy.rs',
        'rust/crates/aws/src/lambda/url.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# Regional WAF authorization, rate windows and stack association checks.
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/cfn/waf/compile.rs',
        'rust/crates/aws/src/cfn/waf/tests.rs',
        'rust/crates/aws/src/waf/store.rs',
        'rust/crates/aws/src/waf/store/resources.rs',
        'rust/crates/aws/src/waf/store/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CloudWatchLogsLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudWatchLogsLifecycle'].update({
        'rust/crates/aws/src/logs/input.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'RESTProxyEventBoundary' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['RESTProxyEventBoundary'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNFinalCleanupACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNFinalCleanupACK'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/cfn/waf/compile.rs',
        'rust/crates/aws/src/cfn/waf/tests.rs',
        'rust/crates/aws/src/waf/store.rs',
        'rust/crates/aws/src/waf/store/resources.rs',
        'rust/crates/aws/src/waf/store/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNEventHistory'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/cfn/waf/compile.rs',
        'rust/crates/aws/src/cfn/waf/tests.rs',
        'rust/crates/aws/src/waf/store.rs',
        'rust/crates/aws/src/waf/store/resources.rs',
        'rust/crates/aws/src/waf/store/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'WAFRequestEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['WAFRequestEvaluation'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/cfn/waf/compile.rs',
        'rust/crates/aws/src/cfn/waf/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/aws/src/waf/rate.rs',
        'rust/crates/aws/src/waf/store.rs',
        'rust/crates/aws/src/waf/store/resources.rs',
        'rust/crates/aws/src/waf/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/rules/src/waf/evaluate.rs',
        'rust/crates/rules/src/waf/tests.rs',
        'rust/crates/rules/src/waf/validate.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'WAFAssociationAuthorization' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['WAFAssociationAuthorization'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/cfn/waf/compile.rs',
        'rust/crates/aws/src/cfn/waf/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/aws/src/waf/rate.rs',
        'rust/crates/aws/src/waf/store.rs',
        'rust/crates/aws/src/waf/store/resources.rs',
        'rust/crates/aws/src/waf/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/rules/src/waf/evaluate.rs',
        'rust/crates/rules/src/waf/tests.rs',
        'rust/crates/rules/src/waf/validate.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'WAFRateLimit' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['WAFRateLimit'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/cfn/waf/compile.rs',
        'rust/crates/aws/src/cfn/waf/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/aws/src/waf/rate.rs',
        'rust/crates/aws/src/waf/store.rs',
        'rust/crates/aws/src/waf/store/resources.rs',
        'rust/crates/aws/src/waf/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/rules/src/waf/evaluate.rs',
        'rust/crates/rules/src/waf/tests.rs',
        'rust/crates/rules/src/waf/validate.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNWAFBinding' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNWAFBinding'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/cfn/waf/compile.rs',
        'rust/crates/aws/src/cfn/waf/tests.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/aws/src/waf/rate.rs',
        'rust/crates/aws/src/waf/store.rs',
        'rust/crates/aws/src/waf/store/resources.rs',
        'rust/crates/aws/src/waf/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/rules/src/waf/evaluate.rs',
        'rust/crates/rules/src/waf/tests.rs',
        'rust/crates/rules/src/waf/validate.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'DelegatedRoleRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DelegatedRoleRouting'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CFNCustomResourceStack' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNCustomResourceStack'].update({
        'rust/crates/aws/src/cfn.rs',
        'rust/crates/aws/src/cfn/compile.rs',
        'rust/crates/aws/src/cfn/store.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/cfn/waf/compile.rs',
        'rust/crates/aws/src/cfn/waf/tests.rs',
        'rust/crates/aws/src/waf/store.rs',
        'rust/crates/aws/src/waf/store/resources.rs',
        'rust/crates/aws/src/waf/store/tests.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'GatewayMethods' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['GatewayMethods'].update({
        'rust/crates/aws/src/apigateway.rs',
        'rust/crates/aws/src/cfn/waf.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/aws/src/waf.rs',
        'rust/crates/aws/src/waf/fields.rs',
        'rust/crates/aws/src/waf/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/waf.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# Regional Standard queue lifecycle, receipt handles, batch deletion and storage budgets.
if 'SQSLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SQSLifecycle'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sqs.rs',
        'rust/crates/aws/src/sqs/capabilities.json',
        'rust/crates/aws/src/sqs/input.rs',
        'rust/crates/aws/src/sqs/output.rs',
        'rust/crates/aws/src/sqs/store.rs',
        'rust/crates/aws/src/sqs/store/batch.rs',
        'rust/crates/aws/src/sqs/store/messages.rs',
        'rust/crates/aws/src/sqs/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sqs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SQSStorageBudget' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SQSStorageBudget'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sqs.rs',
        'rust/crates/aws/src/sqs/capabilities.json',
        'rust/crates/aws/src/sqs/input.rs',
        'rust/crates/aws/src/sqs/output.rs',
        'rust/crates/aws/src/sqs/store.rs',
        'rust/crates/aws/src/sqs/store/batch.rs',
        'rust/crates/aws/src/sqs/store/messages.rs',
        'rust/crates/aws/src/sqs/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sqs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SQSConsoleEpoch' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SQSConsoleEpoch'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/sqs.rs',
        'rust/crates/aws/src/sqs/capabilities.json',
        'rust/crates/aws/src/sqs/input.rs',
        'rust/crates/aws/src/sqs/output.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sqs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SNSQueueFanout' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSQueueFanout'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sqs.rs',
        'rust/crates/aws/src/sqs/capabilities.json',
        'rust/crates/aws/src/sqs/input.rs',
        'rust/crates/aws/src/sqs/output.rs',
        'rust/crates/aws/src/sqs/store.rs',
        'rust/crates/aws/src/sqs/store/batch.rs',
        'rust/crates/aws/src/sqs/store/messages.rs',
        'rust/crates/aws/src/sqs/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sqs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SQSBatchDeletion' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SQSBatchDeletion'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sqs.rs',
        'rust/crates/aws/src/sqs/capabilities.json',
        'rust/crates/aws/src/sqs/input.rs',
        'rust/crates/aws/src/sqs/output.rs',
        'rust/crates/aws/src/sqs/store.rs',
        'rust/crates/aws/src/sqs/store/batch.rs',
        'rust/crates/aws/src/sqs/store/messages.rs',
        'rust/crates/aws/src/sqs/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sqs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/sqs.rs',
        'rust/crates/aws/src/sqs/capabilities.json',
        'rust/crates/aws/src/sqs/input.rs',
        'rust/crates/aws/src/sqs/output.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sqs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/sqs.rs',
        'rust/crates/aws/src/sqs/capabilities.json',
        'rust/crates/aws/src/sqs/input.rs',
        'rust/crates/aws/src/sqs/output.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sqs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# SNS Query admission, subscription ownership, publication, local SQS fanout and policy lifetime.
if 'SQSLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SQSLifecycle'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SQSStorageBudget' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SQSStorageBudget'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SNSLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSLifecycle'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/aws/src/sns/store/publication.rs',
        'rust/crates/aws/src/sns/store/subscriptions.rs',
        'rust/crates/aws/src/sns/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/policy.rs',
        'rust/crates/rules/src/policy/validate.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SNSAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSAdmission'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/aws/src/sns/store/publication.rs',
        'rust/crates/aws/src/sns/store/subscriptions.rs',
        'rust/crates/aws/src/sns/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/policy.rs',
        'rust/crates/rules/src/policy/validate.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SNSQueueFanout' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSQueueFanout'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/aws/src/sns/store/publication.rs',
        'rust/crates/aws/src/sns/store/subscriptions.rs',
        'rust/crates/aws/src/sns/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/policy.rs',
        'rust/crates/rules/src/policy/validate.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SNSSubscriptionReadback' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSSubscriptionReadback'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/aws/src/sns/store/publication.rs',
        'rust/crates/aws/src/sns/store/subscriptions.rs',
        'rust/crates/aws/src/sns/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/policy.rs',
        'rust/crates/rules/src/policy/validate.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SNSConsoleResponseAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSConsoleResponseAdmission'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/aws/src/sns/store/publication.rs',
        'rust/crates/aws/src/sns/store/subscriptions.rs',
        'rust/crates/aws/src/sns/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/policy.rs',
        'rust/crates/rules/src/policy/validate.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SNSNotificationPolicyLifetime' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSNotificationPolicyLifetime'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/aws/src/sns/store/publication.rs',
        'rust/crates/aws/src/sns/store/subscriptions.rs',
        'rust/crates/aws/src/sns/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/policy.rs',
        'rust/crates/rules/src/policy/validate.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/sns.rs',
        'rust/crates/aws/src/sns/capabilities.json',
        'rust/crates/aws/src/sns/input.rs',
        'rust/crates/aws/src/sns/policy.rs',
        'rust/crates/aws/src/sns/store/fanout.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/sns.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# DynamoDB regional admission, key validation, generation-bound table and item state.
if 'DynamoDBLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DynamoDBLifecycle'].update({
        'rust/crates/aws/src/dynamodb.rs',
        'rust/crates/aws/src/dynamodb/capabilities.json',
        'rust/crates/aws/src/dynamodb/input.rs',
        'rust/crates/aws/src/dynamodb/store.rs',
        'rust/crates/aws/src/dynamodb/store/items.rs',
        'rust/crates/aws/src/dynamodb/store/tests.rs',
        'rust/crates/aws/src/dynamodb/value.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/dynamodb.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'DynamoDBAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DynamoDBAdmission'].update({
        'rust/crates/aws/src/dynamodb.rs',
        'rust/crates/aws/src/dynamodb/capabilities.json',
        'rust/crates/aws/src/dynamodb/input.rs',
        'rust/crates/aws/src/dynamodb/store.rs',
        'rust/crates/aws/src/dynamodb/store/items.rs',
        'rust/crates/aws/src/dynamodb/store/tests.rs',
        'rust/crates/aws/src/dynamodb/value.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/dynamodb.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'DynamoDBConsoleEpoch' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DynamoDBConsoleEpoch'].update({
        'rust/crates/aws/src/dynamodb.rs',
        'rust/crates/aws/src/dynamodb/capabilities.json',
        'rust/crates/aws/src/dynamodb/input.rs',
        'rust/crates/aws/src/dynamodb/store.rs',
        'rust/crates/aws/src/dynamodb/store/items.rs',
        'rust/crates/aws/src/dynamodb/store/tests.rs',
        'rust/crates/aws/src/dynamodb/value.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/aws/src/unique.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/dynamodb.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/logs.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/dynamodb.rs',
        'rust/crates/aws/src/dynamodb/capabilities.json',
        'rust/crates/aws/src/dynamodb/input.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/dynamodb.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/dynamodb.rs',
        'rust/crates/aws/src/dynamodb/capabilities.json',
        'rust/crates/aws/src/dynamodb/input.rs',
        'rust/crates/aws/src/lib.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/dynamodb.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# Auto Scaling Plans and table capacity updates.
if 'DynamoDBLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DynamoDBLifecycle'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/plans.rs',
        'rust/crates/aws/src/plans/capabilities.json',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/plans.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/plans.rs',
        'rust/crates/aws/src/plans/capabilities.json',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/plans.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AutoScalingPlanTargets' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AutoScalingPlanTargets'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/plans.rs',
        'rust/crates/aws/src/plans/capabilities.json',
        'rust/crates/aws/src/plans/describe.rs',
        'rust/crates/aws/src/plans/store.rs',
        'rust/crates/aws/src/plans/tests.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/plans.rs',
        'rust/crates/rules/src/plans/instruction.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'ScalingPlanConsole' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['ScalingPlanConsole'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/plans.rs',
        'rust/crates/aws/src/plans/capabilities.json',
        'rust/crates/aws/src/plans/describe.rs',
        'rust/crates/aws/src/plans/store.rs',
        'rust/crates/aws/src/plans/tests.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/plans.rs',
        'rust/crates/rules/src/plans/instruction.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/plans.rs',
        'rust/crates/aws/src/plans/capabilities.json',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/plans.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# SimpleDB Query admission, conditions, metadata and cursor lifetimes.
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SimpleDBLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SimpleDBLifecycle'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/aws/src/simpledb/store.rs',
        'rust/crates/aws/src/simpledb/store/page.rs',
        'rust/crates/aws/src/simpledb/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/rules/src/simpledb/select.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SimpleDBPageCursor' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SimpleDBPageCursor'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/aws/src/simpledb/store.rs',
        'rust/crates/aws/src/simpledb/store/page.rs',
        'rust/crates/aws/src/simpledb/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/rules/src/simpledb/select.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SimpleDBQueryAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SimpleDBQueryAdmission'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/aws/src/simpledb/store.rs',
        'rust/crates/aws/src/simpledb/store/page.rs',
        'rust/crates/aws/src/simpledb/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/rules/src/simpledb/select.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SimpleDBDomainMetadata' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SimpleDBDomainMetadata'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/aws/src/simpledb/store.rs',
        'rust/crates/aws/src/simpledb/store/page.rs',
        'rust/crates/aws/src/simpledb/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/rules/src/simpledb/select.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SimpleDBConsoleEpoch' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SimpleDBConsoleEpoch'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/aws/src/simpledb/store.rs',
        'rust/crates/aws/src/simpledb/store/page.rs',
        'rust/crates/aws/src/simpledb/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/rules/src/simpledb/select.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SimpleDBAttributeDelete' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SimpleDBAttributeDelete'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/aws/src/simpledb/store.rs',
        'rust/crates/aws/src/simpledb/store/page.rs',
        'rust/crates/aws/src/simpledb/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/rules/src/simpledb/select.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SimpleDBSelectPage' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SimpleDBSelectPage'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/aws/src/simpledb/store.rs',
        'rust/crates/aws/src/simpledb/store/page.rs',
        'rust/crates/aws/src/simpledb/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/rules/src/simpledb/select.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SimpleDBSelectConsoleEpoch' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SimpleDBSelectConsoleEpoch'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/aws/src/simpledb/store.rs',
        'rust/crates/aws/src/simpledb/store/page.rs',
        'rust/crates/aws/src/simpledb/store/tests.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/rules/src/simpledb/select.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/simpledb.rs',
        'rust/crates/aws/src/simpledb/capabilities.json',
        'rust/crates/aws/src/simpledb/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/simpledb.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

# AWS regex compilation and the pure Base64 transform used by CFN and WAF.
if 'StackOwnership' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['StackOwnership'].update({
        'rust/crates/aws/src/cfn/pattern.rs',
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'CFNConditionAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNConditionAdmission'].update({
        'rust/crates/aws/src/cfn/pattern.rs',
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'CFNFinalCleanupACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNFinalCleanupACK'].update({
        'rust/crates/aws/src/cfn/pattern.rs',
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'CFNConditionMemoDepth' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNConditionMemoDepth'].update({
        'rust/crates/aws/src/cfn/pattern.rs',
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'CFNPhysicalResourceACK' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNPhysicalResourceACK'].update({
        'rust/crates/aws/src/cfn/pattern.rs',
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'CFNEventHistory' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNEventHistory'].update({
        'rust/crates/aws/src/cfn/pattern.rs',
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'CFNParameterSnapshot' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNParameterSnapshot'].update({
        'rust/crates/aws/src/cfn/pattern.rs',
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'WAFRequestEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['WAFRequestEvaluation'].update({
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'WAFAssociationAuthorization' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['WAFAssociationAuthorization'].update({
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'WAFRateLimit' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['WAFRateLimit'].update({
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'CFNParameterRuleAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNParameterRuleAdmission'].update({
        'rust/crates/aws/src/cfn/pattern.rs',
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })
if 'CFNWAFBinding' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CFNWAFBinding'].update({
        'rust/crates/rules/src/aws/base64.rs',
        'rust/crates/rules/src/aws.rs',
    })

# DynamoDB raw JSON field validation and surrogate normalization.
if 'DynamoDBLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DynamoDBLifecycle'].update({
        'rust/crates/aws/src/parameters/wire.rs',
    })
if 'DynamoDBAdmission' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DynamoDBAdmission'].update({
        'rust/crates/aws/src/parameters/wire.rs',
    })
if 'DynamoDBConsoleEpoch' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['DynamoDBConsoleEpoch'].update({
        'rust/crates/aws/src/parameters/wire.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/parameters/wire.rs',
    })

# Regional metrics, completed-minute alarms and the transactional incident action.
if 'SNSLifecycle' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSLifecycle'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/monitoring.rs',
        'rust/crates/aws/src/monitoring/incident.rs',
        'rust/crates/aws/src/monitoring/incident/catalog.rs',
        'rust/crates/aws/src/monitoring/incident/contacts.rs',
        'rust/crates/aws/src/monitoring/incident/tests.rs',
        'rust/crates/aws/src/monitoring/store/alarms.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/monitoring.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'SNSQueueFanout' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['SNSQueueFanout'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/monitoring.rs',
        'rust/crates/aws/src/monitoring/incident.rs',
        'rust/crates/aws/src/monitoring/incident/catalog.rs',
        'rust/crates/aws/src/monitoring/incident/contacts.rs',
        'rust/crates/aws/src/monitoring/incident/tests.rs',
        'rust/crates/aws/src/monitoring/store/alarms.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/monitoring.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IAMConditionEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IAMConditionEvaluation'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/monitoring.rs',
        'rust/crates/aws/src/monitoring/capabilities.json',
        'rust/crates/aws/src/monitoring/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/monitoring.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CloudWatchMetricTransaction' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudWatchMetricTransaction'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/monitoring.rs',
        'rust/crates/aws/src/monitoring/capabilities.json',
        'rust/crates/aws/src/monitoring/incident.rs',
        'rust/crates/aws/src/monitoring/incident/catalog.rs',
        'rust/crates/aws/src/monitoring/incident/contacts.rs',
        'rust/crates/aws/src/monitoring/incident/tests.rs',
        'rust/crates/aws/src/monitoring/input.rs',
        'rust/crates/aws/src/monitoring/store.rs',
        'rust/crates/aws/src/monitoring/store/alarms.rs',
        'rust/crates/aws/src/monitoring/store/document.rs',
        'rust/crates/aws/src/monitoring/store/page.rs',
        'rust/crates/aws/src/monitoring/store/tests.rs',
        'rust/crates/aws/src/monitoring/xml.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/monitoring.rs',
        'rust/crates/rules/src/monitoring/alarm_form.rs',
        'rust/crates/rules/src/monitoring/form.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'CloudWatchAlarmEvaluation' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['CloudWatchAlarmEvaluation'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/monitoring.rs',
        'rust/crates/aws/src/monitoring/capabilities.json',
        'rust/crates/aws/src/monitoring/incident.rs',
        'rust/crates/aws/src/monitoring/incident/catalog.rs',
        'rust/crates/aws/src/monitoring/incident/contacts.rs',
        'rust/crates/aws/src/monitoring/incident/tests.rs',
        'rust/crates/aws/src/monitoring/input.rs',
        'rust/crates/aws/src/monitoring/store.rs',
        'rust/crates/aws/src/monitoring/store/alarms.rs',
        'rust/crates/aws/src/monitoring/store/document.rs',
        'rust/crates/aws/src/monitoring/store/page.rs',
        'rust/crates/aws/src/monitoring/store/tests.rs',
        'rust/crates/aws/src/monitoring/xml.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/monitoring.rs',
        'rust/crates/rules/src/monitoring/alarm_form.rs',
        'rust/crates/rules/src/monitoring/form.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'IncidentManagerRecords' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['IncidentManagerRecords'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/monitoring.rs',
        'rust/crates/aws/src/monitoring/incident.rs',
        'rust/crates/aws/src/monitoring/incident/catalog.rs',
        'rust/crates/aws/src/monitoring/incident/contacts.rs',
        'rust/crates/aws/src/monitoring/incident/tests.rs',
        'rust/crates/aws/src/monitoring/store/alarms.rs',
        'rust/crates/aws/src/schema.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/monitoring.rs',
        'rust/crates/simulator/src/ingress.rs',
    })
if 'AWSServiceRouting' in REQUIRED_SOURCE_SCOPES:
    REQUIRED_SOURCE_SCOPES['AWSServiceRouting'].update({
        'rust/crates/aws/src/lib.rs',
        'rust/crates/aws/src/monitoring.rs',
        'rust/crates/aws/src/monitoring/capabilities.json',
        'rust/crates/aws/src/monitoring/input.rs',
        'rust/crates/cli/src/server.rs',
        'rust/crates/rules/src/lib.rs',
        'rust/crates/rules/src/monitoring.rs',
        'rust/crates/simulator/src/ingress.rs',
    })

for _mime_scope in ['CloudWatchMetricTransaction', 'CloudWatchAlarmEvaluation', 'AWSServiceRouting', 'IAMConditionEvaluation']:
    if _mime_scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_mime_scope].add('rust/crates/rules/src/logs.rs')

# Query VPC lifecycle and inventory share IAM, network and catalog ownership checks.
for _vpc_model in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'EC2DetachedNetworkACLRules',
    'EC2DetachedSecurityGroupRules',
    'EC2InternetGatewayAttachment',
    'EC2InternetGatewayLifecycle',
    'EC2LegacyNativeMainRepair',
    'EC2NativeDefaultRouteLifecycle',
    'EC2NativeIPv4RouteSet',
    'EC2NativeNetworkACLAssociation',
    'EC2NativeRouteAssociationLifecycle',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetPublicIPv4',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2RouteTableInventoryPages',
    'EC2RouteTableRead',
    'EC2SecurityGroupRead',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _vpc_model in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_vpc_model].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/selection.rs',
            'rust/crates/aws/src/ec2/selection/filters.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/store/catalog.rs',
            'rust/crates/aws/src/ec2/store/ownership.rs',
            'rust/crates/aws/src/ec2/store/tests.rs',
            'rust/crates/aws/src/ec2/xml.rs',
            'rust/crates/aws/src/lib.rs',
            'rust/crates/aws/src/parameters/wire.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# CloudFormation owns its VPC independently from the EC2 native lifecycle.
for _stack_vpc in (
    'AWSServiceRouting',
    'CanonicalVMComposition',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _stack_vpc in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_stack_vpc].update({
            'rust/crates/aws/src/cfn.rs',
            'rust/crates/aws/src/cfn/compile.rs',
            'rust/crates/aws/src/cfn/store.rs',
            'rust/crates/aws/src/cfn/vpc.rs',
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/store.rs',
        })

# Native VPC tag operations share the VPC ownership checks.
for _vpc_tags in (
    'AWSServiceRouting',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _vpc_tags in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_vpc_tags].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/store/ownership.rs',
            'rust/crates/aws/src/ec2/tags.rs',
            'rust/crates/aws/src/ec2/tags/tests.rs',
        })

# Route table reads bind the inventory and both identities.
for _route_read in (
    'AWSServiceRouting',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2RouteTableInventoryPages',
    'EC2RouteTableRead',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _route_read in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_route_read].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/routes.rs',
            'rust/crates/aws/src/ec2/routes/page.rs',
            'rust/crates/aws/src/ec2/routes/projection.rs',
            'rust/crates/aws/src/ec2/routes/tests.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/store/ownership.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# Native subnet lifecycle, parent and ACL checks.
for _subnet_graph in (
    'ALBNativePlacement',
    'AWSServiceRouting',
    'EC2NativeNetworkACLAssociation',
    'EC2NativeRouteAssociationLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetPublicIPv4',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'EVSSelfDeployed',
    'IAMConditionEvaluation',
):
    if _subnet_graph in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_subnet_graph].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/selection.rs',
            'rust/crates/aws/src/ec2/selection/filters.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/store/catalog.rs',
            'rust/crates/aws/src/ec2/store/ownership.rs',
            'rust/crates/aws/src/ec2/subnet.rs',
            'rust/crates/aws/src/ec2/subnet/acl.rs',
            'rust/crates/aws/src/ec2/subnet/catalog_state.rs',
            'rust/crates/aws/src/ec2/subnet/read.rs',
            'rust/crates/aws/src/ec2/subnet/tests.rs',
        })

# Native tags check subnet parents before and after updates.
for _sub_tags in (
    'AWSServiceRouting',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _sub_tags in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_sub_tags].update({
            'rust/crates/aws/src/ec2/tags.rs',
            'rust/crates/aws/src/ec2/tags/tests.rs',
        })

# Native gateway inventory, attachment and route references.
for _igw_native in (
    'AWSServiceRouting',
    'EC2InternetGatewayAttachment',
    'EC2InternetGatewayInventoryPages',
    'EC2InternetGatewayLifecycle',
    'EC2NativeDefaultRouteLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _igw_native in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_igw_native].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/gateway.rs',
            'rust/crates/aws/src/ec2/gateway/attachment.rs',
            'rust/crates/aws/src/ec2/gateway/attachment/routes.rs',
            'rust/crates/aws/src/ec2/gateway/inventory.rs',
            'rust/crates/aws/src/ec2/gateway/page.rs',
            'rust/crates/aws/src/ec2/gateway/query.rs',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/store/ownership.rs',
            'rust/crates/aws/src/ec2/tags.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# Native route tables, associations, IPv4 changes and projection.
for _native_routes in (
    'AWSServiceRouting',
    'EC2InternetGatewayAttachment',
    'EC2InternetGatewayInventoryPages',
    'EC2InternetGatewayLifecycle',
    'EC2NativeDefaultRouteLifecycle',
    'EC2NativeIPv4RouteSet',
    'EC2NativeRouteAssociationLifecycle',
    'EC2NativeRouteAssociationReplacement',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2RouteTableInventoryPages',
    'EC2RouteTableRead',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _native_routes in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_native_routes].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/gateway.rs',
            'rust/crates/aws/src/ec2/gateway/inventory.rs',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/routes.rs',
            'rust/crates/aws/src/ec2/routes/association.rs',
            'rust/crates/aws/src/ec2/routes/association/edge.rs',
            'rust/crates/aws/src/ec2/routes/association/persistence.rs',
            'rust/crates/aws/src/ec2/routes/association/tests.rs',
            'rust/crates/aws/src/ec2/routes/mutation.rs',
            'rust/crates/aws/src/ec2/routes/mutation/input.rs',
            'rust/crates/aws/src/ec2/routes/mutation/ipv4.rs',
            'rust/crates/aws/src/ec2/routes/mutation/ipv4/catalog.rs',
            'rust/crates/aws/src/ec2/routes/mutation/ipv4/input.rs',
            'rust/crates/aws/src/ec2/routes/mutation/replay.rs',
            'rust/crates/aws/src/ec2/routes/mutation/tests.rs',
            'rust/crates/aws/src/ec2/routes/page.rs',
            'rust/crates/aws/src/ec2/routes/projection.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/tags.rs',
            'rust/crates/aws/src/ec2/tags/tests.rs',
        })

# Stack network topology, typed claims and internet gateway inventory.
for _stack_networks in (
    'AWSServiceRouting',
    'EC2InternetGatewayAttachment',
    'EC2InternetGatewayInventoryPages',
    'EC2InternetGatewayLifecycle',
    'EC2NativeDefaultRouteLifecycle',
    'EC2NativeIPv4RouteSet',
    'EC2NativeRouteAssociationLifecycle',
    'EC2NativeRouteAssociationReplacement',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2RouteTableInventoryPages',
    'EC2RouteTableRead',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _stack_networks in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_stack_networks].update({
            'rust/crates/aws/src/cfn.rs',
            'rust/crates/aws/src/cfn/compile.rs',
            'rust/crates/aws/src/cfn/store.rs',
            'rust/crates/aws/src/cfn/vpc.rs',
            'rust/crates/aws/src/cfn/vpc/topology.rs',
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/gateway.rs',
            'rust/crates/aws/src/ec2/gateway/cloudformation.rs',
            'rust/crates/aws/src/ec2/gateway/cloudformation/compile.rs',
            'rust/crates/aws/src/ec2/gateway/cloudformation/permissions.rs',
            'rust/crates/aws/src/ec2/gateway/inventory.rs',
            'rust/crates/aws/src/ec2/gateway/page.rs',
            'rust/crates/aws/src/ec2/routes.rs',
            'rust/crates/aws/src/ec2/routes/projection.rs',
            'rust/crates/aws/src/ec2/routes/stack.rs',
            'rust/crates/aws/src/ec2/routes/stack/tests.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/store/ownership.rs',
        })

# Security groups and network ACL ownership and operations.
for _security_acl in (
    'AWSServiceRouting',
    'EC2DetachedNetworkACLRules',
    'EC2DetachedSecurityGroupRules',
    'EC2InternetGatewayAttachment',
    'EC2InternetGatewayInventoryPages',
    'EC2InternetGatewayLifecycle',
    'EC2NativeDefaultRouteLifecycle',
    'EC2NativeIPv4RouteSet',
    'EC2NativeNetworkACLAssociation',
    'EC2NativeRouteAssociationLifecycle',
    'EC2NativeRouteAssociationReplacement',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2RouteTableInventoryPages',
    'EC2RouteTableRead',
    'EC2SecurityGroupRead',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _security_acl in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_security_acl].update({
            'rust/crates/aws/src/cfn/vpc.rs',
            'rust/crates/aws/src/cfn/vpc/security.rs',
            'rust/crates/aws/src/cfn/vpc/topology.rs',
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/acl.rs',
            'rust/crates/aws/src/ec2/acl/association.rs',
            'rust/crates/aws/src/ec2/acl/entry.rs',
            'rust/crates/aws/src/ec2/acl/input.rs',
            'rust/crates/aws/src/ec2/acl/lifecycle.rs',
            'rust/crates/aws/src/ec2/acl/tests.rs',
            'rust/crates/aws/src/ec2/acl/view.rs',
            'rust/crates/aws/src/ec2/gateway/cloudformation/compile.rs',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/security.rs',
            'rust/crates/aws/src/ec2/security/catalog.rs',
            'rust/crates/aws/src/ec2/security/discovery.rs',
            'rust/crates/aws/src/ec2/security/query.rs',
            'rust/crates/aws/src/ec2/security/storage.rs',
            'rust/crates/aws/src/ec2/security/tests.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/store/ownership.rs',
            'rust/crates/aws/src/ec2/subnet.rs',
            'rust/crates/aws/src/ec2/subnet/acl.rs',
            'rust/crates/aws/src/ec2/tags.rs',
        })

# Instance discovery and console capabilities.
for _instance_inventory in (
    'AWSServiceRouting',
    'EC2DetachedNetworkACLRules',
    'EC2DetachedSecurityGroupRules',
    'EC2InternetGatewayAttachment',
    'EC2InternetGatewayInventoryPages',
    'EC2InternetGatewayLifecycle',
    'EC2NativeDefaultRouteLifecycle',
    'EC2NativeIPv4RouteSet',
    'EC2NativeNetworkACLAssociation',
    'EC2NativeRouteAssociationLifecycle',
    'EC2NativeRouteAssociationReplacement',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2ReadDiscovery',
    'EC2RouteTableInventoryPages',
    'EC2RouteTableRead',
    'EC2SecurityGroupRead',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
):
    if _instance_inventory in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_instance_inventory].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/capabilities.json',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/instances.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# Legacy VPC main route repair.
for _repair_model in (
    'CatalogResourceLifecycle',
    'EC2DetachedSecurityGroupRules',
    'EC2LegacyNativeMainRepair',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeVPCChildren',
    'EC2NativeVPCMainRoute',
    'EC2VPCDNSAttributes',
):
    if _repair_model in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_repair_model].update({
            'rust/Cargo.lock',
            'rust/crates/aws/src/cfn/vpc/security.rs',
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/routes.rs',
            'rust/crates/aws/src/ec2/routes/projection.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/ec2/store/catalog.rs',
            'rust/crates/aws/src/ec2/store/repair.rs',
            'rust/crates/aws/src/ec2/store/repair/inspect.rs',
            'rust/crates/aws/src/ec2/store/repair/tests.rs',
            'rust/crates/cli/Cargo.toml',
            'rust/crates/cli/src/main.rs',
            'rust/crates/cli/src/repair.rs',
            'rust/crates/cli/src/repair/files.rs',
            'rust/crates/simulator/src/lib.rs',
        })

# EC2 rule changes.
for _rule_mutation in (
    'AWSServiceRouting',
    'CanonicalVMComposition',
    'CatalogResourceLifecycle',
    'CloudShellEnvironment',
    'EC2DetachedSecurityGroupRules',
    'EC2NativeVPCChildren',
    'EC2SecurityGroupRead',
    'EC2VPCOwnership',
    'IAMConditionEvaluation',
    'StackIngressRevocation',
):
    if _rule_mutation in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_rule_mutation].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/capabilities.json',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/security.rs',
            'rust/crates/aws/src/ec2/security/rules.rs',
            'rust/crates/aws/src/ec2/security/rules/change.rs',
            'rust/crates/aws/src/ec2/security/rules/change/catalog.rs',
            'rust/crates/aws/src/ec2/security/rules/change/stack.rs',
            'rust/crates/aws/src/ec2/security/rules/change/tests.rs',
            'rust/crates/aws/src/ec2/security/rules/input.rs',
            'rust/crates/aws/src/ec2/security/rules/input/form.rs',
            'rust/crates/aws/src/ec2/security/rules/input/tests.rs',
            'internal/aws/catalog/models/ec2.json',
        })

# Route 53 public zones and saved answers.
for _dns_model in (
    'AWSServiceRouting',
    'IAMConditionEvaluation',
    'Route53AtomicBatch',
    'SESLocalDomainProof',
):
    if _dns_model in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_dns_model].update({
            'rust/crates/aws/src/lib.rs',
            'rust/crates/aws/src/route53.rs',
            'rust/crates/aws/src/route53/capabilities.json',
            'rust/crates/aws/src/route53/dns.rs',
            'rust/crates/aws/src/route53/input.rs',
            'rust/crates/aws/src/route53/output.rs',
            'rust/crates/aws/src/route53/store.rs',
            'rust/crates/aws/src/route53/tests.rs',
            'rust/crates/aws/src/route53/xml.rs',
            'rust/crates/cli/src/server.rs',
            'rust/crates/simulator/src/ingress.rs',
            'rust/crates/simulator/src/lib.rs',
        })

# ELB v2 control plane.
for _elb_control in (
    'ALBNativePlacement',
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2SecurityGroupRead',
    'ELBTargetLifecycle',
    'IAMConditionEvaluation',
    'VpcOriginReferenceLifecycle',
    'WAFRequestEvaluation',
):
    if _elb_control in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_elb_control].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/store.rs',
            'rust/crates/aws/src/elb.rs',
            'rust/crates/aws/src/elb/form.rs',
            'rust/crates/aws/src/elb/form/action.rs',
            'rust/crates/aws/src/elb/instance.rs',
            'rust/crates/aws/src/elb/query.rs',
            'rust/crates/aws/src/elb/query/describe.rs',
            'rust/crates/aws/src/elb/store.rs',
            'rust/crates/aws/src/elb/store/list.rs',
            'rust/crates/aws/src/elb/store/placement.rs',
            'rust/crates/aws/src/elb/store/registration.rs',
            'rust/crates/aws/src/elb/tags.rs',
            'rust/crates/aws/src/elb/tests.rs',
            'rust/crates/aws/src/elb/xml.rs',
            'rust/crates/aws/src/lib.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# ELB listener traffic and target checks.
for _elb_listener in (
    'ALBNativePlacement',
    'AWSServiceRouting',
    'CFNCallbackLifecycle',
    'CFNCustomResourceStack',
    'CFNFinalCleanupACK',
    'CFNPhysicalResourceACK',
    'CatalogResourceLifecycle',
    'CloudWatchLogsLifecycle',
    'DelegatedRoleRouting',
    'EC2NativeSubnetLifecycle',
    'EC2SecurityGroupRead',
    'ELBTargetLifecycle',
    'GatewayMethods',
    'IAMConditionEvaluation',
    'LambdaExecutionRoleBridge',
    'LambdaLogTailDisclosure',
    'LambdaSourceEdit',
    'NativeIAMOwnership',
    'RESTDeploymentSnapshot',
    'RESTProxyEventBoundary',
    'RESTRouteMatching',
    'STSSessionLifecycle',
    'StackOwnership',
    'VpcOriginReferenceLifecycle',
    'WAFRequestEvaluation',
):
    if _elb_listener in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_elb_listener].update({
            'rust/crates/aws/src/elb.rs',
            'rust/crates/aws/src/elb/capabilities.json',
            'rust/crates/aws/src/elb/codec.rs',
            'rust/crates/aws/src/elb/health.rs',
            'rust/crates/aws/src/elb/health/tests.rs',
            'rust/crates/aws/src/elb/traffic.rs',
            'rust/crates/aws/src/lambda/invoke.rs',
            'rust/crates/cli/src/server.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# CloudFormation ELBv2 resources.
for _elb_stack in (
    'ALBNativePlacement',
    'AWSServiceRouting',
    'CFNCallbackLifecycle',
    'CFNConditionAdmission',
    'CFNConditionMemoDepth',
    'CFNCustomResourceStack',
    'CFNEventHistory',
    'CFNFinalCleanupACK',
    'CFNNativeIAMTransaction',
    'CFNParameterRuleAdmission',
    'CFNParameterSnapshot',
    'CFNPhysicalResourceACK',
    'CFNWAFBinding',
    'CanonicalVMComposition',
    'CatalogResourceLifecycle',
    'CloudWatchLogsLifecycle',
    'DelegatedRoleRouting',
    'EC2InternetGatewayAttachment',
    'EC2InternetGatewayInventoryPages',
    'EC2InternetGatewayLifecycle',
    'EC2NativeDefaultRouteLifecycle',
    'EC2NativeIPv4RouteSet',
    'EC2NativeRouteAssociationLifecycle',
    'EC2NativeRouteAssociationReplacement',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetTags',
    'EC2NativeVPCChildren',
    'EC2NativeVPCDeleteReview',
    'EC2NativeVPCMainRoute',
    'EC2NativeVPCTags',
    'EC2RouteTableInventoryPages',
    'EC2RouteTableRead',
    'EC2SecurityGroupRead',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'ELBTargetLifecycle',
    'GatewayMethods',
    'IAMBuiltinPinTransaction',
    'IAMConditionEvaluation',
    'IAMInstanceProfiles',
    'IAMManagedPolicies',
    'LambdaExecutionRoleBridge',
    'LambdaLogTailDisclosure',
    'LambdaSourceEdit',
    'NativeIAMOwnership',
    'ObjectStore',
    'RESTDeploymentSnapshot',
    'RESTProxyEventBoundary',
    'RESTRouteMatching',
    'S3MultipartState',
    'S3Versions',
    'STSSessionLifecycle',
    'StackIngressRevocation',
    'StackOwnership',
    'VpcOriginReferenceLifecycle',
    'WAFAssociationAuthorization',
    'WAFRateLimit',
    'WAFRequestEvaluation',
):
    if _elb_stack in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_elb_stack].update({
            'rust/crates/aws/src/cfn.rs',
            'rust/crates/aws/src/cfn/compile.rs',
            'rust/crates/aws/src/cfn/elb.rs',
            'rust/crates/aws/src/cfn/elb/declaration.rs',
            'rust/crates/aws/src/cfn/elb/tests.rs',
            'rust/crates/aws/src/cfn/store.rs',
            'rust/crates/aws/src/cfn/waf.rs',
            'rust/crates/aws/src/elb/capabilities.json',
        })

# Regional SDK service admission.
for _sdk_regional in (
    'ALBNativePlacement',
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'DelegatedRoleRouting',
    'EC2NativeSubnetLifecycle',
    'EC2SecurityGroupRead',
    'ELBTargetLifecycle',
    'IAMConditionEvaluation',
    'LambdaExecutionRoleBridge',
    'LambdaLogTailDisclosure',
    'LambdaSourceEdit',
    'NativeIAMOwnership',
    'ObjectStore',
    'ParticipantSessionLifecycle',
    'S3MultipartState',
    'S3Versions',
    'STSSessionLifecycle',
    'VpcOriginReferenceLifecycle',
    'WAFRequestEvaluation',
):
    if _sdk_regional in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_sdk_regional].update({
            'rust/crates/aws/src/sdk.rs',
            'rust/crates/rules/src/sdk.rs',
        })

# Stack-owned STS identities.
for _stack_session in (
    'ALBNativePlacement',
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'ConsoleHandoff',
    'DelegatedRoleRouting',
    'EC2NativeSubnetLifecycle',
    'EC2SecurityGroupRead',
    'ELBTargetLifecycle',
    'IAMConditionEvaluation',
    'LambdaExecutionRoleBridge',
    'LambdaLogTailDisclosure',
    'LambdaSourceEdit',
    'NativeIAMOwnership',
    'ObjectStore',
    'ParticipantSessionLifecycle',
    'S3MultipartState',
    'S3Versions',
    'STSSessionLifecycle',
    'VpcOriginReferenceLifecycle',
    'WAFRequestEvaluation',
):
    if _stack_session in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_stack_session].update({
            'rust/crates/aws/src/sdk/sessions.rs',
            'rust/crates/aws/src/sdk/sessions/role.rs',
            'rust/crates/aws/src/sdk/sessions/tests.rs',
        })

# EC2 volumes and snapshots.
for _ec2_ebs in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'EC2NativeSubnetTags',
    'EC2NativeVPCTags',
    'IAMConditionEvaluation',
):
    if _ec2_ebs in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_ec2_ebs].update({
            'rust/crates/aws/src/ebs.rs',
            'rust/crates/aws/src/ebs/protection.rs',
            'rust/crates/aws/src/ebs/tests.rs',
            'rust/crates/aws/src/ebs/volume.rs',
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/capabilities.json',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/selection.rs',
            'rust/crates/aws/src/ec2/selection/blocks.rs',
            'rust/crates/aws/src/ec2/selection/blocks/tests.rs',
            'rust/crates/aws/src/ec2/selection/blocks/wire.rs',
            'rust/crates/aws/src/ec2/selection/filters.rs',
            'rust/crates/aws/src/ec2/tags.rs',
            'rust/crates/aws/src/ec2/tags/tests.rs',
            'rust/crates/aws/src/lib.rs',
        })

# EC2 VPC dependency reads.
for _ec2_preflight in (
    'ALBNativePlacement',
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'EC2DetachedSecurityGroupRules',
    'EC2NativeSubnetLifecycle',
    'EC2NativeVPCChildren',
    'EC2SecurityGroupRead',
    'IAMConditionEvaluation',
):
    if _ec2_preflight in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_ec2_preflight].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/input.rs',
            'rust/crates/aws/src/ec2/preflight.rs',
            'rust/crates/aws/src/ec2/preflight/output.rs',
            'rust/crates/aws/src/ec2/preflight/tests.rs',
            'rust/crates/aws/src/ec2/security/rules.rs',
            'rust/crates/aws/src/ec2/security/rules/input.rs',
            'rust/crates/aws/src/ec2/security/rules/input/form.rs',
            'rust/crates/aws/src/ec2/selection.rs',
            'rust/crates/aws/src/ec2/selection/filters.rs',
        })

# IAM capabilities.
for _iam_caps in (
    'AWSServiceRouting',
    'CFNNativeIAMTransaction',
    'CFNWAFBinding',
    'EC2GuestAttachmentLifecycle',
    'FirehoseS3Delivery',
    'IAMAccessKeyMetadata',
    'IAMBuiltinPinTransaction',
    'IAMConditionEvaluation',
    'IAMInstanceProfiles',
    'IAMManagedPolicies',
    'NativeIAMOwnership',
    'STSSessionLifecycle',
):
    if _iam_caps in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_iam_caps].update({
            'rust/crates/aws/src/roles.rs',
            'rust/crates/aws/src/roles/capabilities.json',
            'rust/crates/aws/src/roles/tests.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# CloudFormation capabilities.
for _cfn_caps in (
    'AWSServiceRouting',
    'CFNConditionAdmission',
    'CFNConditionMemoDepth',
    'CFNCustomResourceStack',
    'CFNEventHistory',
    'CFNFinalCleanupACK',
    'CFNNativeIAMTransaction',
    'CFNParameterRuleAdmission',
    'CFNParameterSnapshot',
    'CFNPhysicalResourceACK',
    'CFNWAFBinding',
    'CanonicalVMComposition',
    'CatalogResourceLifecycle',
    'EC2InternetGatewayInventoryPages',
    'EC2NativeNetworkACLAssociation',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeVPCChildren',
    'EC2RouteTableInventoryPages',
    'ECSTaskRevisionLifecycle',
    'IAMBuiltinPinTransaction',
    'IAMConditionEvaluation',
    'SSMInventorySnapshots',
    'STSSessionLifecycle',
    'StackOwnership',
    'VpcOriginReferenceLifecycle',
):
    if _cfn_caps in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_cfn_caps].update({
            'rust/crates/aws/src/cfn.rs',
            'rust/crates/aws/src/cfn/capabilities.json',
            'rust/crates/simulator/src/ingress.rs',
        })

# CloudFormation VPC origins.
for _vpc_origin in (
    'AWSServiceRouting',
    'CFNConditionAdmission',
    'CFNConditionMemoDepth',
    'CFNCustomResourceStack',
    'CFNEventHistory',
    'CFNFinalCleanupACK',
    'CFNNativeIAMTransaction',
    'CFNParameterRuleAdmission',
    'CFNParameterSnapshot',
    'CFNPhysicalResourceACK',
    'CFNWAFBinding',
    'CanonicalVMComposition',
    'EC2InternetGatewayInventoryPages',
    'EC2NativeNetworkACLAssociation',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeVPCChildren',
    'EC2RouteTableInventoryPages',
    'ECSTaskRevisionLifecycle',
    'IAMBuiltinPinTransaction',
    'IAMConditionEvaluation',
    'SSMInventorySnapshots',
    'STSSessionLifecycle',
    'StackOwnership',
    'VpcOriginReferenceLifecycle',
):
    if _vpc_origin in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_vpc_origin].update({
            'rust/crates/aws/src/cfn.rs',
            'rust/crates/aws/src/cfn/compile.rs',
            'rust/crates/aws/src/cfn/origin.rs',
            'rust/crates/aws/src/cfn/origin/tests.rs',
            'rust/crates/aws/src/cfn/store.rs',
            'rust/crates/rules/src/cfn.rs',
            'rust/crates/rules/src/cfn/origin.rs',
        })

# CloudFormation ECS task definitions.
for _cfn_tasks in (
    'AWSServiceRouting',
    'CFNConditionAdmission',
    'CFNConditionMemoDepth',
    'CFNCustomResourceStack',
    'CFNEventHistory',
    'CFNFinalCleanupACK',
    'CFNNativeIAMTransaction',
    'CFNParameterRuleAdmission',
    'CFNParameterSnapshot',
    'CFNPhysicalResourceACK',
    'CFNWAFBinding',
    'CanonicalVMComposition',
    'CatalogResourceLifecycle',
    'EC2InternetGatewayInventoryPages',
    'EC2NativeNetworkACLAssociation',
    'EC2NativeRouteTableLifecycle',
    'EC2NativeVPCChildren',
    'EC2RouteTableInventoryPages',
    'ECSTaskRevisionLifecycle',
    'IAMBuiltinPinTransaction',
    'IAMConditionEvaluation',
    'SSMInventorySnapshots',
    'STSSessionLifecycle',
    'StackOwnership',
    'VpcOriginReferenceLifecycle',
):
    if _cfn_tasks in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_cfn_tasks].update({
            'rust/crates/aws/src/cfn.rs',
            'rust/crates/aws/src/cfn/compile.rs',
            'rust/crates/aws/src/cfn/ecs.rs',
            'rust/crates/aws/src/cfn/ecs/input.rs',
            'rust/crates/aws/src/cfn/ecs/tests.rs',
            'rust/crates/aws/src/cfn/store.rs',
            'rust/crates/rules/src/cfn.rs',
            'rust/crates/rules/src/cfn/ecs.rs',
            'rust/crates/rules/src/policy.rs',
            'rust/crates/rules/src/policy/validate.rs',
        })

# Browser CPython host and worker.
for _browser_python in (
    'CatalogResourceLifecycle',
    'LambdaExecutionRoleBridge',
    'LambdaLogTailDisclosure',
    'LambdaSourceEdit',
):
    if _browser_python in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_browser_python].update({
            'rust/crates/browser/python/README.md',
            'rust/crates/browser/python/loader.mjs',
            'rust/crates/browser/python/loader.test.mjs',
            'rust/crates/browser/python/runner.mjs',
            'rust/crates/browser/python/runner.test.mjs',
            'rust/crates/browser/python/wasi.mjs',
            'rust/crates/browser/python/worker.mjs',
            'rust/crates/python/Cargo.toml',
            'rust/crates/python/src/browser.rs',
            'rust/crates/python/src/browser/platform.rs',
            'rust/crates/python/src/exchange.rs',
            'rust/crates/python/src/execution.rs',
            'rust/crates/python/src/frame.rs',
            'rust/crates/python/src/lib.rs',
            'rust/crates/python/src/native/run.rs',
            'rust/crates/python/src/package.rs',
            'rust/crates/python/src/pinned.rs',
            'rust/crates/python/src/tree.rs',
            'rust/crates/python/src/wasi.rs',
        })

# Browser SSM profile and frame transfer.
for _browser_ssm in (
    'AWSServiceRouting',
    'BrowserSessions',
    'CloudTrailEventHistory',
    'ConsoleHandoff',
    'IAMConditionEvaluation',
    'ProviderActor',
    'ProviderPath',
    'SSMBatchDeletion',
    'SSMDocumentState',
    'SSMDocumentVersionPage',
    'SSMDurableCommands',
    'SSMInventorySnapshots',
    'SSMParameterState',
    'SSMSecureString',
    'STSSessionLifecycle',
):
    if _browser_ssm in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_browser_ssm].update({
            'rust/crates/browser/Cargo.toml',
            'rust/crates/browser/check.mjs',
            'rust/crates/browser/src/lib.rs',
            'rust/crates/simulator/Cargo.toml',
            'rust/crates/simulator/build.rs',
            'rust/crates/simulator/src/access.rs',
            'rust/crates/simulator/src/access/handoff.rs',
            'rust/crates/simulator/src/ingress.rs',
            'rust/crates/simulator/src/lib.rs',
            'rust/crates/simulator/src/schema.rs',
        })

# Browser Lambda integration.
for _worker_lambda in (
    'AWSServiceRouting',
    'BrowserSessions',
    'CatalogResourceLifecycle',
    'CloudTrailEventHistory',
    'CloudWatchLogsLifecycle',
    'ConsoleHandoff',
    'DelegatedRoleRouting',
    'IAMConditionEvaluation',
    'LambdaExecutionRoleBridge',
    'LambdaLogTailDisclosure',
    'LambdaSourceEdit',
    'NativeIAMOwnership',
    'ProviderActor',
    'ProviderPath',
    'SSMParameterState',
):
    if _worker_lambda in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_worker_lambda].update({
            'rust/crates/aws/Cargo.toml',
            'rust/crates/aws/src/lambda.rs',
            'rust/crates/aws/src/lambda/bridge.rs',
            'rust/crates/aws/src/lambda/browser.rs',
            'rust/crates/aws/src/lambda/browser/tests.rs',
            'rust/crates/aws/src/lambda/execution.rs',
            'rust/crates/aws/src/lambda/invoke.rs',
            'rust/crates/aws/src/lambda/source.rs',
            'rust/crates/aws/src/lambda/source/archive.rs',
            'rust/crates/aws/src/lambda/url/visit.rs',
            'rust/crates/aws/src/lib.rs',
            'rust/crates/aws/src/schema.rs',
            'rust/crates/browser/Cargo.toml',
            'rust/crates/browser/src/lambda.rs',
            'rust/crates/browser/src/lib.rs',
            'rust/crates/browser/worker/README.md',
            'rust/crates/browser/worker/lambda.test.mjs',
            'rust/crates/browser/worker/simulator.mjs',
            'rust/crates/browser/worker/simulator.test.mjs',
            'rust/crates/python/Cargo.toml',
            'rust/crates/python/src/execution.rs',
            'rust/crates/python/src/frame.rs',
            'rust/crates/python/src/lib.rs',
            'rust/crates/python/src/names.rs',
            'rust/crates/python/src/package.rs',
            'rust/crates/python/src/package/browser.rs',
            'rust/crates/python/src/package/tests.rs',
            'rust/crates/python/src/tree.rs',
            'rust/crates/simulator/Cargo.toml',
            'rust/crates/simulator/build.rs',
            'rust/crates/simulator/src/ingress.rs',
            'rust/crates/simulator/src/ingress/worker.rs',
            'rust/crates/simulator/src/schema.rs',
        })

# Selected catalog models and exported operation definitions.
for _scope in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/Cargo.toml',
            'rust/crates/aws-catalog/build.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/model.rs',
            'rust/crates/aws-catalog/src/spec.rs',
        })

# Guest bundle, seed and QMP
for _scope in (
    'CanonicalVMComposition',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/Cargo.toml',
            'rust/crates/guest/src/bundle.rs',
            'rust/crates/guest/src/bundle/archive.rs',
            'rust/crates/guest/src/bundle/embedded.rs',
            'rust/crates/guest/src/bundle/manifest.rs',
            'rust/crates/guest/src/bundle/storage.rs',
            'rust/crates/guest/src/bundle/tests.rs',
            'rust/crates/guest/src/lib.rs',
            'rust/crates/guest/src/qmp.rs',
            'rust/crates/guest/src/qmp/error.rs',
            'rust/crates/guest/src/qmp/protocol.rs',
            'rust/crates/guest/src/qmp/tests.rs',
            'rust/crates/guest/src/seed.rs',
            'rust/crates/guest/src/seed/iso.rs',
            'rust/crates/guest/src/seed/tests.rs',
            'rust/crates/wire/src/local.rs',
            'rust/crates/wire/src/local/unicode.rs',
        })

# Guest command, QGA and session lifecycle
for _scope in (
    'CanonicalVMComposition',
    'GuestCommandLifecycle',
    'ParticipantSessionLifecycle',
    'SSMDurableCommands',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/Cargo.toml',
            'rust/crates/guest/src/channel.rs',
            'rust/crates/guest/src/command.rs',
            'rust/crates/guest/src/command/durable.rs',
            'rust/crates/guest/src/command/error.rs',
            'rust/crates/guest/src/command/lifecycle.rs',
            'rust/crates/guest/src/command/tests.rs',
            'rust/crates/guest/src/lib.rs',
            'rust/crates/guest/src/qga.rs',
            'rust/crates/guest/src/qga/context.rs',
            'rust/crates/guest/src/qga/error.rs',
            'rust/crates/guest/src/qga/protocol.rs',
            'rust/crates/guest/src/qga/tests.rs',
            'rust/crates/guest/src/qmp.rs',
            'rust/crates/guest/src/qmp/tests.rs',
            'rust/crates/guest/src/session.rs',
            'rust/crates/guest/src/session/error.rs',
            'rust/crates/guest/src/session/protocol.rs',
            'rust/crates/guest/src/session/tests.rs',
            'rust/crates/guest/src/session/transport.rs',
        })

# Private Ethernet framing and bounded sessions
for _scope in (
    'ARPTrustedReply',
    'FrameCodecLifecycle',
    'NICSessionBookkeeping',
    'OwnedProbeDispatchPolicy',
    'PacketAdmission',
    'TCPRouteClassification',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/lib.rs',
            'rust/crates/guest/src/net.rs',
            'rust/crates/guest/src/net/arp.rs',
            'rust/crates/guest/src/net/arp/tests.rs',
            'rust/crates/guest/src/net/frame.rs',
            'rust/crates/guest/src/net/frame/tests.rs',
            'rust/crates/guest/src/net/packet.rs',
            'rust/crates/guest/src/net/packet/tests.rs',
            'rust/crates/guest/src/net/routes.rs',
            'rust/crates/guest/src/net/routes/tests.rs',
            'rust/crates/guest/src/net/sessions.rs',
            'rust/crates/guest/src/net/sessions/delivery.rs',
            'rust/crates/guest/src/net/sessions/state.rs',
            'rust/crates/guest/src/net/sessions/tests.rs',
        })

# Guest preflight checks
for _scope in (
    'CanonicalVMComposition',
    'MacPreparationAdmission',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/Cargo.toml',
            'rust/crates/guest/src/bin/guesthvf-preflight/cli.rs',
            'rust/crates/guest/src/bin/guesthvf-preflight/main.rs',
            'rust/crates/guest/src/bin/guesthvf-preflight/tests.rs',
            'rust/crates/guest/src/bin/guesthvf-preflight/verify.rs',
            'rust/crates/guest/src/bundle/storage.rs',
            'rust/crates/guest/src/hvf.rs',
            'rust/crates/guest/src/hvf/image.rs',
            'rust/crates/guest/src/hvf/image/tests.rs',
            'rust/crates/guest/src/hvf/tests.rs',
            'rust/crates/guest/src/lib.rs',
        })

# Guest lease, preparation and recovery
for _scope in (
    'CanonicalVMComposition',
    'CloudShellEnvironment',
    'DurableGuestLease',
    'ParticipantSessionLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/lease.rs',
            'rust/crates/guest/src/lib.rs',
            'rust/crates/guest/src/vm.rs',
            'rust/crates/guest/src/vm/control.rs',
            'rust/crates/guest/src/vm/launch.rs',
            'rust/crates/guest/src/vm/network.rs',
            'rust/crates/guest/src/vm/prepare.rs',
            'rust/crates/guest/src/vm/prepare/storage.rs',
            'rust/crates/guest/src/vm/prepare/tests.rs',
            'rust/crates/guest/src/vm/recover.rs',
            'rust/crates/guest/src/vm/recover/storage.rs',
            'rust/crates/guest/src/vm/recover/tests.rs',
            'rust/crates/guest/src/vm/session.rs',
        })

# Native child ownership and lifetime
for _scope in (
    'CanonicalVMComposition',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/cli/Cargo.toml',
            'rust/crates/cli/src/main.rs',
            'rust/crates/guest/Cargo.toml',
            'rust/crates/guest/src/lib.rs',
            'rust/crates/guest/src/process.rs',
            'rust/crates/guest/src/process/attempt.rs',
            'rust/crates/guest/src/process/darwin.rs',
            'rust/crates/guest/src/process/darwin/platform.rs',
            'rust/crates/guest/src/process/darwin/platform/inherited.rs',
            'rust/crates/guest/src/process/darwin/protocol.rs',
            'rust/crates/guest/src/process/darwin/supervisor.rs',
            'rust/crates/guest/src/process/linux.rs',
            'rust/crates/guest/src/process/linux/platform.rs',
            'rust/crates/guest/src/process/linux/tests.rs',
            'rust/crates/guest/src/process/nic.rs',
            'rust/crates/guest/src/process/nic/tests.rs',
            'rust/crates/guest/src/qga/context.rs',
            'rust/crates/guest/tests/supervisor.rs',
            'rust/crates/guest/tests/supervisor/darwin.rs',
        })

# Private NIC launch from an immutable seed
for _scope in (
    'CanonicalVMComposition',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/vm.rs',
            'rust/crates/guest/src/vm/nic.rs',
            'rust/crates/guest/src/vm/prepare/tests.rs',
        })

# Battle runtime admission and monotonic clock
for _scope in (
    'CanonicalVMComposition',
    'OwnedClockQualification',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/Cargo.toml',
            'rust/crates/guest/src/battle.rs',
            'rust/crates/guest/src/battle/admission.rs',
            'rust/crates/guest/src/battle/document.rs',
            'rust/crates/guest/src/battle/storage.rs',
            'rust/crates/guest/src/battle/tests.rs',
            'rust/crates/guest/src/lib.rs',
            'rust/crates/guest/src/probeclock.rs',
            'rust/crates/guest/src/probeclock/http.rs',
            'rust/crates/guest/src/probeclock/platform.rs',
            'rust/crates/guest/src/probeclock/platform/tests.rs',
            'rust/crates/guest/src/probeclock/tests.rs',
        })

# Battle asset retention
for _scope in (
    'CanonicalVMComposition',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/battle.rs',
            'rust/crates/guest/src/battle/loader.rs',
            'rust/crates/guest/src/battle/loader/tests.rs',
            'rust/crates/guest/src/bundle.rs',
        })

# Retained HTTP probe commands and bounded observation
for _scope in (
    'CommandDispatchLifecycle',
    'HTTPObservationLifecycle',
    'OwnedClockQualification',
    'ProbeOperationLifecycle',
    'StackIngressRevocation',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/lib.rs',
            'rust/crates/guest/src/probe.rs',
            'rust/crates/guest/src/probe/command.rs',
            'rust/crates/guest/src/probe/command/tests.rs',
            'rust/crates/guest/src/probe/header.rs',
            'rust/crates/guest/src/probe/header/tests.rs',
            'rust/crates/guest/src/probe/observer.rs',
            'rust/crates/guest/src/probe/observer/tests.rs',
            'rust/crates/guest/src/probe/operation.rs',
            'rust/crates/guest/src/probe/operation/tests.rs',
            'rust/crates/guest/src/probe/scope.rs',
            'rust/crates/guest/src/probe/scope/tests.rs',
            'rust/crates/guest/src/probe/wire.rs',
            'rust/crates/guest/src/probe/wire/tests.rs',
        })

# Battle registry and signed operator responses
for _scope in (
    'CanonicalVMComposition',
    'OwnedClockQualification',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/battle.rs',
            'rust/crates/guest/src/battle/capabilities.rs',
            'rust/crates/guest/src/battle/capabilities/registry.rs',
            'rust/crates/guest/src/battle/capabilities/registry/origin.rs',
            'rust/crates/guest/src/battle/capabilities/registry/registration.rs',
            'rust/crates/guest/src/battle/capabilities/registry/tests.rs',
            'rust/crates/guest/src/battle/capabilities/response.rs',
            'rust/crates/guest/src/battle/capabilities/response/tests.rs',
            'rust/crates/guest/src/battle/capabilities/tests.rs',
            'rust/crates/guest/src/battle/document.rs',
            'rust/crates/guest/src/probeclock/http.rs',
        })

# Observation and local frame acceptance lifetime
for _scope in (
    'HTTPObservationLifecycle',
    'OwnedProbeSessionLifecycle',
    'PassiveServiceBoundary',
    'ProbeOperationLifecycle',
    'StackIngressRevocation',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/probe.rs',
            'rust/crates/guest/src/probe/exchange.rs',
            'rust/crates/guest/src/probe/exchange/tests.rs',
            'rust/crates/guest/src/probe/observer.rs',
            'rust/crates/guest/src/probe/observer/tests.rs',
            'rust/crates/guest/src/probe/outcome.rs',
            'rust/crates/guest/src/probe/outcome/tests.rs',
            'rust/crates/guest/src/probe/passive.rs',
            'rust/crates/guest/src/probe/passive/tests.rs',
        })

# EC2 instance compilation and immutable plans
for _scope in (
    'CanonicalVMComposition',
    'EC2InstanceStackConsole',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/battle.rs',
            'rust/crates/guest/src/battle/instance.rs',
            'rust/crates/guest/src/battle/instance/properties.rs',
            'rust/crates/guest/src/battle/instance/tests.rs',
        })

# Private EC2 NIC and QGA readiness
for _scope in (
    'CanonicalVMComposition',
    'OwnedProbeAttachmentLifecycle',
    'OwnedProbeDispatchPolicy',
    'OwnedProbeSessionLifecycle',
    'StackIngressRevocation',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/guest/src/battle/instance.rs',
            'rust/crates/guest/src/battle/instance/nic.rs',
            'rust/crates/guest/src/battle/instance/nic/tests.rs',
            'rust/crates/guest/src/probe.rs',
            'rust/crates/guest/src/probe/attachment.rs',
            'rust/crates/guest/src/probe/attachment/dial.rs',
            'rust/crates/guest/src/probe/attachment/tests.rs',
            'rust/crates/guest/src/probe/exchange/tests.rs',
            'rust/crates/guest/src/probe/owned.rs',
            'rust/crates/guest/src/probe/owned/tests.rs',
            'rust/crates/guest/src/probe/owned/transaction.rs',
            'rust/crates/guest/src/qga.rs',
            'rust/crates/guest/src/qga/readiness.rs',
            'rust/crates/guest/src/qga/readiness/tests.rs',
        })

# SQLite guest lease generations and IAM profile identity
for _scope in (
    'CanonicalVMComposition',
    'DurableGuestLease',
    'EC2GuestAttachmentLifecycle',
    'StackIngressRevocation',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/Cargo.toml',
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/lease.rs',
            'rust/crates/aws/src/ec2/lease/attachment.rs',
            'rust/crates/aws/src/ec2/lease/database.rs',
            'rust/crates/aws/src/ec2/lease/error.rs',
            'rust/crates/aws/src/ec2/lease/tests.rs',
            'rust/crates/aws/src/roles.rs',
            'rust/crates/aws/src/roles/profiles/state.rs',
        })

# EC2 instance runtime publication and cancellation
for _scope in (
    'CanonicalVMComposition',
    'EC2GuestAttachmentLifecycle',
    'StackIngressRevocation',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/Cargo.toml',
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/lease.rs',
            'rust/crates/aws/src/ec2/runtime.rs',
            'rust/crates/aws/src/ec2/runtime/tests.rs',
            'rust/crates/guest/src/battle/instance.rs',
            'rust/crates/guest/src/battle/instance/fleet.rs',
            'rust/crates/guest/src/battle/instance/fleet/attempt.rs',
            'rust/crates/guest/src/battle/instance/fleet/machine.rs',
            'rust/crates/guest/src/battle/instance/fleet/tests.rs',
        })

# EC2 guest attachment registration and drain
for _scope in (
    'CanonicalVMComposition',
    'DurableGuestLease',
    'EC2GuestAttachmentLifecycle',
    'OwnedProbeAttachmentLifecycle',
    'StackIngressRevocation',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/Cargo.toml',
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/coordinator.rs',
            'rust/crates/aws/src/ec2/coordinator/capture.rs',
            'rust/crates/aws/src/ec2/coordinator/journal.rs',
            'rust/crates/aws/src/ec2/coordinator/tests.rs',
            'rust/crates/aws/src/ec2/coordinator/tests/mock.rs',
            'rust/crates/aws/src/ec2/lease.rs',
            'rust/crates/aws/src/ec2/lease/database.rs',
            'rust/crates/aws/src/ec2/lease/error.rs',
        })

# EC2 stack network leases and transaction fencing
for _scope in (
    'CanonicalVMComposition',
    'CloudShellEnvironment',
    'EC2DetachedNetworkACLRules',
    'EC2LegacyNativeMainRepair',
    'EC2NativeRouteAssociationReplacement',
    'EC2NativeSubnetLifecycle',
    'EC2NativeSubnetPublicIPv4',
    'EC2NativeVPCMainRoute',
    'EC2VPCDNSAttributes',
    'EC2VPCOwnership',
    'StackIngressRevocation',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/network.rs',
            'rust/crates/aws/src/ec2/network/actor.rs',
            'rust/crates/aws/src/ec2/network/database.rs',
            'rust/crates/aws/src/ec2/network/tests.rs',
            'rust/crates/aws/src/ec2/network/topology.jsonl',
            'rust/crates/aws/src/ec2/store.rs',
        })

# Canonical EC2 commands and participant session adapters
for _scope in (
    'CanonicalVMComposition',
    'DurableGuestLease',
    'NativeCommandIssuer',
    'ParticipantSessionLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/command_journal.rs',
            'rust/crates/aws/src/ec2/command_journal/record.rs',
            'rust/crates/aws/src/ec2/command_journal/tests.rs',
            'rust/crates/aws/src/ec2/lease.rs',
            'rust/crates/guest/src/battle/instance.rs',
            'rust/crates/guest/src/battle/instance/commands.rs',
            'rust/crates/guest/src/battle/instance/commands/tests.rs',
            'rust/crates/guest/src/battle/instance/commands/tests/mock.rs',
            'rust/crates/guest/src/battle/instance/commands/worker.rs',
            'rust/crates/guest/src/battle/instance/sessions.rs',
            'rust/crates/guest/src/battle/instance/sessions/channel.rs',
            'rust/crates/guest/src/battle/instance/sessions/tests.rs',
        })

# SSM command reservations and observation fences
for _scope in (
    'DurableGuestLease',
    'NativeCommandIssuer',
    'SSMDurableCommands',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/src/ec2/command_journal.rs',
            'rust/crates/aws/src/ec2/command_journal/record.rs',
            'rust/crates/aws/src/ec2/command_journal/store.rs',
            'rust/crates/aws/src/ec2/command_journal/store/tests.rs',
            'rust/crates/aws/src/ec2/command_journal/store/tests/replay.rs',
            'rust/crates/aws/src/ec2/command_journal/tests.rs',
        })

# EC2 VM preparation, retained stack attempts and metadata
for _scope in (
    'CanonicalVMComposition',
    'CloudShellEnvironment',
    'DurableGuestLease',
    'InstanceMetadataTokens',
    'RDSGuestPeerPreflight',
    'RDSStackDatabase',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/src/ec2.rs',
            'rust/crates/aws/src/ec2/adapter.rs',
            'rust/crates/aws/src/ec2/adapter/tests.rs',
            'rust/crates/aws/src/ec2/completed.rs',
            'rust/crates/aws/src/ec2/completed/tests.rs',
            'rust/crates/aws/src/ec2/completed/tests/fixture.rs',
            'rust/crates/aws/src/ec2/metadata.rs',
            'rust/crates/aws/src/ec2/metadata/tests.rs',
            'rust/crates/aws/src/ec2/runtime.rs',
            'rust/crates/aws/src/ec2/runtime/tests.rs',
            'rust/crates/aws/src/ec2/vm_journal.rs',
            'rust/crates/aws/src/ec2/vm_journal/tests.rs',
            'rust/crates/guest/src/battle/instance.rs',
            'rust/crates/guest/src/battle/instance/backend.rs',
            'rust/crates/guest/src/battle/instance/backend/lifecycle.rs',
            'rust/crates/guest/src/battle/instance/backend/provider.rs',
            'rust/crates/guest/src/battle/instance/backend/tests.rs',
            'rust/crates/guest/src/battle/instance/backend/tests/mock.rs',
            'rust/crates/guest/src/qga/context.rs',
        })

# SSM native command API, listing and page state
for _scope in (
    'NativeCommandIssuer',
    'SSMDurableCommands',
    'SSMInventorySnapshots',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/src/ec2/command_journal.rs',
            'rust/crates/aws/src/ec2/command_journal/record.rs',
            'rust/crates/aws/src/ec2/command_journal/store.rs',
            'rust/crates/aws/src/ec2/command_journal/store/list.rs',
            'rust/crates/aws/src/ec2/command_journal/store/list/scope.rs',
            'rust/crates/aws/src/ec2/command_journal/store/list/tests.rs',
            'rust/crates/aws/src/ec2/command_journal/store/native.rs',
            'rust/crates/aws/src/ec2/lease.rs',
            'rust/crates/aws/src/ec2/lease/database.rs',
            'rust/crates/aws/src/ssm.rs',
            'rust/crates/aws/src/ssm/commands.rs',
            'rust/crates/aws/src/ssm/commands/tests.rs',
            'rust/crates/aws/src/ssm/commands/tests/replay.rs',
            'rust/crates/aws/src/ssm/commands/tests/source.jsonl',
            'rust/crates/aws/src/ssm/commands/wire.rs',
            'rust/crates/aws/src/ssm/commands/wire/tests.rs',
        })

# SSM Session Manager data channel
for _scope in (
    'CloudShellEnvironment',
    'ParticipantSessionLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/Cargo.toml',
            'rust/crates/aws/src/ssm.rs',
            'rust/crates/aws/src/ssm/channel.rs',
            'rust/crates/aws/src/ssm/channel/frame.rs',
            'rust/crates/aws/src/ssm/channel/frames.txt',
            'rust/crates/aws/src/ssm/channel/opening.rs',
            'rust/crates/aws/src/ssm/channel/payload.rs',
            'rust/crates/aws/src/ssm/channel/tests.rs',
        })

# CloudShell environment and terminal
for _scope in (
    'CloudShellEnvironment',
    'ParticipantSessionLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws/Cargo.toml',
            'rust/crates/aws/src/cloudshell.rs',
            'rust/crates/aws/src/cloudshell/environment.rs',
            'rust/crates/aws/src/cloudshell/environment/lifecycle.rs',
            'rust/crates/aws/src/cloudshell/environment/tests.rs',
            'rust/crates/aws/src/cloudshell/terminal.rs',
            'rust/crates/aws/src/cloudshell/terminal/tests.rs',
            'rust/crates/aws/src/cloudshell/terminal/tests/attach.rs',
            'rust/crates/aws/src/lib.rs',
            'rust/crates/simulator/src/cloudshell.rs',
            'rust/crates/simulator/src/cloudshell/browser_tests.rs',
            'rust/crates/simulator/src/cloudshell/configured.rs',
            'rust/crates/simulator/src/cloudshell/tests.rs',
            'rust/crates/simulator/src/ingress.rs',
            'rust/crates/simulator/src/lib.rs',
        })

# Catalog protocol and modeled wire values
for _scope in (
    'AppConfigDeployments',
    'CatalogResourceLifecycle',
    'CodeArtifactPackages',
    'ControlTowerEnabledControls',
    'GlacierArchiveJobs',
    'SavingsPlanPurchase',
    'SecurityIRCases',
    'TNBPackageOnboarding',
    'TrustedAdvisorAuthoredState',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/Cargo.toml',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/model.rs',
            'rust/crates/aws-catalog/src/query.rs',
            'rust/crates/aws-catalog/src/query/form.rs',
            'rust/crates/aws-catalog/src/query/tests.rs',
            'rust/crates/aws-catalog/src/raw.rs',
            'rust/crates/aws-catalog/src/rest.rs',
            'rust/crates/aws-catalog/src/rest/date.rs',
            'rust/crates/aws-catalog/src/rest/input.rs',
            'rust/crates/aws-catalog/src/rest/tests.rs',
            'rust/crates/aws-catalog/src/xml.rs',
            'rust/crates/aws-catalog/src/xml/scalar.rs',
            'rust/crates/aws-catalog/src/xml/tests.rs',
        })

# Catalog validation, persistence conversion and output projection
for _scope in (
    'AppConfigDeployments',
    'CatalogResourceLifecycle',
    'CodeArtifactPackages',
    'ControlTowerEnabledControls',
    'GlacierArchiveJobs',
    'SavingsPlanPurchase',
    'SecurityIRCases',
    'TNBPackageOnboarding',
    'TrustedAdvisorAuthoredState',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/Cargo.toml',
            'rust/crates/aws-catalog/build.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/raw.rs',
            'rust/crates/aws-catalog/src/raw/encode.rs',
            'rust/crates/aws-catalog/src/response.rs',
            'rust/crates/aws-catalog/src/response/render.rs',
            'rust/crates/aws-catalog/src/response/tests.rs',
            'rust/crates/aws-catalog/src/rest.rs',
            'rust/crates/aws-catalog/src/rest/date.rs',
            'rust/crates/aws-catalog/src/value.rs',
            'rust/crates/aws-catalog/src/value/pattern.rs',
            'rust/crates/aws-catalog/src/value/project.rs',
            'rust/crates/aws-catalog/src/value/project/scalar.rs',
            'rust/crates/aws-catalog/src/value/project/tests.rs',
            'rust/crates/aws-catalog/src/value/scalar.rs',
            'rust/crates/aws-catalog/src/value/scalar/date.rs',
            'rust/crates/aws-catalog/src/value/scalar/number.rs',
            'rust/crates/aws-catalog/src/value/scalar/tests.rs',
            'rust/crates/aws-catalog/src/value/stamp.rs',
            'rust/crates/aws-catalog/src/value/tests.rs',
            'rust/crates/aws-catalog/src/xml.rs',
            'rust/crates/aws-catalog/src/xml/scalar.rs',
            'rust/generated/catalog-expanded.jsonl',
            'tools/catalogspec/expanded/main.go',
        })

# Catalog resource transactions, pagination and idempotency
for _scope in (
    'A2IHumanLoops',
    'ACMCertificates',
    'ARCSafetyRules',
    'AWSLicenseManagerAssociations',
    'AppConfigDeployments',
    'AppFabricResources',
    'AppRunnerServiceLifecycle',
    'AuroraClusterData',
    'B2BITransformerJob',
    'BackupRecoveryPoints',
    'BeanstalkConfigurationTemplates',
    'BeanstalkEnvironmentDeployments',
    'BedrockFoundationCatalog',
    'BudgetUsageThreshold',
    'CURReportDelivery',
    'CatalogResourceLifecycle',
    'Cloud9Memberships',
    'CloudMapHTTPRegistry',
    'CloudSearchIndex',
    'CodeBuildBuildLifecycle',
    'CodeCommitGitReferences',
    'ComputeOptimizerEnrollment',
    'ConductorGroupBilling',
    'ConductorPricingMembership',
    'ConnectTaskContacts',
    'ContinuumPackageDecisions',
    'DSQLClusterPeering',
    'DataExchangeAssets',
    'DataPipelineCopyRun',
    'DataSyncExecutions',
    'DataZoneSubscriptions',
    'DeadlineTaskLifecycle',
    'DocDBClusterLifecycle',
    'ECSTaskRevisionLifecycle',
    'ECSTaskServiceLifecycle',
    'EVSEnvironments',
    'ElastiCacheSnapshotLifecycle',
    'EntityResolutionMatching',
    'EventBridgeRouting',
    'FISExperimentFault',
    'FirehoseS3Delivery',
    'GameLiftStreamsAssociations',
    'GlacierArchiveJobs',
    'GrafanaWorkspacePermissions',
    'HealthImagingImports',
    'KendraIndexDocuments',
    'KinesisStreamRecords',
    'KinesisVideoRetention',
    'LaunchWizardDeployments',
    'LexDialogLifecycle',
    'LightsailRecords',
    'M2ApplicationVersions',
    'MGNInventory',
    'MQBrokerLifecycle',
    'MWAAEnvironmentRules',
    'MacieClassificationJob',
    'ManagedBlockchainFabric',
    'ManagedFlinkApplications',
    'MarketplaceChangeSets',
    'MediaLiveSchedule',
    'MediaPackageOrigins',
    'MemoryDBClusterACL',
    'MigrationHubTracking',
    'NetworkSecurityManager',
    'OdbClusterLifecycle',
    'OutpostsSiteInventory',
    'PCSClusterLifecycle',
    'PCSQueueAssociations',
    'PersonalizePopularity',
    'PrivateCALifecycle',
    'RDSOwnedGenerationFence',
    'RDSPrivatePostgresTopology',
    'RedshiftDataStatements',
    'ResourceExplorerSearch',
    'ResourceShareInvitations',
    'SARPolicyAuthorizationTarget',
    'SESLocalDomainProof',
    'SESLocalMailbox',
    'SavingsPlanPurchase',
    'SecureBrowserAssociations',
    'SecurityIRCases',
    'ServerlessRepoVersions',
    'ServiceCatalogProvisioning',
    'ServiceQuotaDiscovery',
    'ServiceQuotaRequests',
    'SiteWiseAssets',
    'StandaloneAccountProfile',
    'ThinClientEnvironments',
    'TimestreamRecordLifecycle',
    'UserNotificationsDelivery',
    'VerifiedPermissionsDecision',
    'WellArchitectedMilestones',
    'XRayTraceStore',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/Cargo.toml',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/store.rs',
            'rust/crates/aws-catalog/src/store/page.rs',
            'rust/crates/aws-catalog/src/store/page/list.rs',
            'rust/crates/aws-catalog/src/store/page/tests.rs',
            'rust/crates/aws-catalog/src/store/read.rs',
            'rust/crates/aws-catalog/src/store/read/tests.rs',
            'rust/crates/aws-catalog/src/store/replay.rs',
            'rust/crates/aws-catalog/src/store/replay/tests.rs',
            'rust/crates/aws-catalog/src/store/write.rs',
            'rust/crates/aws-catalog/src/store/write/tests.rs',
        })

# Catalog operation dispatch
for _scope in (
    'A2IHumanLoops',
    'ACMCertificates',
    'ARCSafetyRules',
    'AWSLicenseManagerAssociations',
    'AWSServiceRouting',
    'AgentCoreRuntimeLifecycle',
    'AppConfigDeployments',
    'AppFabricResources',
    'AppRunnerServiceLifecycle',
    'AppStreamProvisioning',
    'AppSyncResolverPath',
    'ApplicationScalingWorker',
    'ArtifactDocumentCatalog',
    'AthenaQueryExecutions',
    'AuditManagerAssessmentReport',
    'AuroraClusterData',
    'B2BITransformerJob',
    'BackupRecoveryPoints',
    'BeanstalkEnvironmentDeployments',
    'BedrockFoundationCatalog',
    'BraketQuantumTasks',
    'BudgetUsageThreshold',
    'CURReportDelivery',
    'CatalogResourceLifecycle',
    'ChimeSDKSessions',
    'CleanRoomsProtectedQuery',
    'Cloud9Memberships',
    'CloudControlParameterRequest',
    'CloudDirectoryGraph',
    'CloudMapHTTPRegistry',
    'CloudSearchIndex',
    'CloudTrailEventHistory',
    'CloudWANPolicyAttachments',
    'CodeArtifactPackages',
    'CodeBuildBuildLifecycle',
    'CodeCommitGitReferences',
    'CodeDeployDeployments',
    'CodeGuruProfilerAggregates',
    'CodePipelineExecutions',
    'CodeStarBranchNotificationDelivery',
    'ComprehendClassification',
    'ComprehendMedicalJobs',
    'ComputeOptimizerEnrollment',
    'ConductorPricingMembership',
    'ConfigRecording',
    'ConnectTaskContacts',
    'ContinuumPackageDecisions',
    'ControlTowerEnabledControls',
    'CostExplorerMeasuredQueries',
    'DMSFullLoadCheckpoint',
    'DSQLClusterPeering',
    'DataExchangeAssets',
    'DataPipelineCopyRun',
    'DataSyncExecutions',
    'DataZoneSubscriptions',
    'DeadlineTaskLifecycle',
    'DetectiveMembership',
    'DevOpsGuruInsights',
    'DeviceFarmDevicePools',
    'DocDBClusterLifecycle',
    'ECSTaskServiceLifecycle',
    'EFSMountTargets',
    'EKSClusterLifecycle',
    'EVSEnvironments',
    'EVSSelfDeployed',
    'EntityResolutionMatching',
    'EventBridgeRouting',
    'FISExperimentFault',
    'FirehoseS3Delivery',
    'FirewallManagerShieldPolicy',
    'FleetWiseVehicles',
    'ForecastDatasetImports',
    'FraudDetectorVersions',
    'GameLiftAnywhereHosting',
    'GameLiftStreamsAssociations',
    'GlacierArchiveJobs',
    'GlobalAcceleratorListeners',
    'GlueVisualJobRun',
    'GrafanaWorkspacePermissions',
    'GreengrassDeployments',
    'GuardDutyFindings',
    'HealthEventVisibility',
    'HealthImagingImports',
    'IoTCertificateAttachments',
    'IoTJobExecutions',
    'IoTWirelessUplinkRouting',
    'KendraIndexDocuments',
    'KeyspacesTypeUse',
    'KinesisStreamRecords',
    'KinesisVideoRetention',
    'LaunchWizardDeployments',
    'LexDialogLifecycle',
    'LightsailRecords',
    'LocationGeofenceEvents',
    'M2ApplicationVersions',
    'MQBrokerLifecycle',
    'MacieClassificationJob',
    'ManagedBlockchainFabric',
    'ManagedBlockchainProposals',
    'ManagedFlinkApplications',
    'MarketplaceAgreements',
    'MarketplaceChangeSets',
    'MediaConnectFlows',
    'MediaLiveSchedule',
    'MediaPackageOrigins',
    'MediaTailorSessions',
    'MemoryDBClusterACL',
    'MigrationHubTracking',
    'NeptuneGraphLifecycle',
    'NetworkSecurityManager',
    'OdbClusterLifecycle',
    'OmicsReferenceImport',
    'OpenSearchDocumentStore',
    'OrganizationsMembership',
    'OrganizationsSCP',
    'PCSClusterLifecycle',
    'PCSQueueAssociations',
    'PersonalizePopularity',
    'PollyLexicons',
    'PrivateCALifecycle',
    'PushLocalSink',
    'QBusinessDocumentIndex',
    'QuickSightSharing',
    'RDSOwnedGenerationFence',
    'RDSPrivatePostgresTopology',
    'RedshiftDataStatements',
    'ResilienceHubAppVersions',
    'ResourceExplorerSearch',
    'ResourceShareInvitations',
    'SARPolicyAuthorizationTarget',
    'SESLocalDomainProof',
    'SESLocalMailbox',
    'SMSLocalSink',
    'SavingsPlanPurchase',
    'SecureBrowserAssociations',
    'SecurityHubFindings',
    'SecurityIRCases',
    'SecurityLakeSubscribers',
    'ServerlessRepoVersions',
    'ServiceCatalogProvisioning',
    'ServiceQuotaDiscovery',
    'ServiceQuotaRequests',
    'ShieldProtectionGroups',
    'SignerRevocation',
    'SimpleWorkflowExecution',
    'SiteWiseAssets',
    'SocialMessagingLink',
    'StandaloneAccountProfile',
    'StorageGatewayAppliance',
    'TNBPackageOnboarding',
    'ThinClientEnvironments',
    'TimestreamRecordLifecycle',
    'TrustedAdvisorAuthoredState',
    'UserNotificationsDelivery',
    'VPCLatticeRequestPath',
    'VerifiedPermissionsDecision',
    'WellArchitectedMilestones',
    'WorkSpacesLifecycle',
    'XRayTraceStore',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/build.rs',
            'rust/crates/aws-catalog/src/detail.rs',
            'rust/crates/aws-catalog/src/detail/tests.rs',
            'rust/crates/aws-catalog/src/dispatch.rs',
            'rust/crates/aws-catalog/src/dispatch/special.rs',
            'rust/crates/aws-catalog/src/dispatch/tests.rs',
            'rust/crates/aws-catalog/src/effective.rs',
            'rust/crates/aws-catalog/src/effective/tests.rs',
            'rust/crates/aws-catalog/src/failure.rs',
            'rust/crates/aws-catalog/src/failure/family.rs',
            'rust/crates/aws-catalog/src/failure/tests.rs',
            'rust/crates/aws-catalog/src/form.rs',
            'rust/crates/aws-catalog/src/form/media.rs',
            'rust/crates/aws-catalog/src/form/tests.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/model.rs',
            'rust/crates/aws-catalog/src/query.rs',
            'rust/crates/aws-catalog/src/query/form.rs',
            'rust/crates/aws-catalog/src/region.rs',
            'rust/crates/aws-catalog/src/region/endpoints.rs',
            'rust/crates/aws-catalog/src/region/tests.rs',
            'rust/crates/aws-catalog/src/route.rs',
            'rust/crates/aws-catalog/src/route/bind.rs',
            'rust/crates/aws-catalog/src/route/tests.rs',
            'rust/crates/aws-catalog/src/spec.rs',
            'rust/crates/aws-catalog/src/validate.rs',
            'rust/crates/aws-catalog/src/validate/tests.rs',
            'rust/crates/aws-catalog/src/wire.rs',
            'rust/crates/aws-catalog/src/wire/json.rs',
            'rust/crates/aws-catalog/src/wire/media.rs',
            'rust/crates/aws-catalog/src/wire/tests.rs',
        })

# Catalog resource identity and admission
for _scope in (
    'A2IHumanLoops',
    'ACMCertificates',
    'ARCSafetyRules',
    'AWSLicenseManagerAssociations',
    'AppConfigDeployments',
    'AppFabricResources',
    'AppRunnerServiceLifecycle',
    'AuroraClusterData',
    'B2BITransformerJob',
    'BackupRecoveryPoints',
    'BeanstalkConfigurationTemplates',
    'BeanstalkEnvironmentDeployments',
    'BedrockFoundationCatalog',
    'BudgetUsageThreshold',
    'CURReportDelivery',
    'CatalogResourceLifecycle',
    'Cloud9Memberships',
    'CloudMapHTTPRegistry',
    'CloudSearchIndex',
    'CodeBuildBuildLifecycle',
    'CodeCommitGitReferences',
    'ComputeOptimizerEnrollment',
    'ConductorGroupBilling',
    'ConductorPricingMembership',
    'ConnectTaskContacts',
    'DSQLClusterPeering',
    'DataExchangeAssets',
    'DataPipelineCopyRun',
    'DataSyncExecutions',
    'DataZoneSubscriptions',
    'DeadlineTaskLifecycle',
    'DocDBClusterLifecycle',
    'ECSTaskRevisionLifecycle',
    'ECSTaskServiceLifecycle',
    'EVSEnvironments',
    'ElastiCacheSnapshotLifecycle',
    'EntityResolutionMatching',
    'EventBridgeRouting',
    'FISExperimentFault',
    'FirehoseS3Delivery',
    'GameLiftStreamsAssociations',
    'GlacierArchiveJobs',
    'GrafanaWorkspacePermissions',
    'HealthImagingImports',
    'KendraIndexDocuments',
    'KinesisStreamRecords',
    'KinesisVideoRetention',
    'LaunchWizardDeployments',
    'LexDialogLifecycle',
    'LightsailRecords',
    'M2ApplicationVersions',
    'MGNInventory',
    'MQBrokerLifecycle',
    'MWAAEnvironmentRules',
    'MacieClassificationJob',
    'ManagedBlockchainFabric',
    'ManagedFlinkApplications',
    'MarketplaceChangeSets',
    'MediaLiveSchedule',
    'MediaPackageOrigins',
    'MemoryDBClusterACL',
    'MigrationHubTracking',
    'NetworkSecurityManager',
    'OdbClusterLifecycle',
    'OutpostsSiteInventory',
    'PCSClusterLifecycle',
    'PCSQueueAssociations',
    'PersonalizePopularity',
    'PrivateCALifecycle',
    'RDSOwnedGenerationFence',
    'RDSPrivatePostgresTopology',
    'RedshiftDataStatements',
    'ResourceExplorerSearch',
    'ResourceShareInvitations',
    'SARPolicyAuthorizationTarget',
    'SESLocalDomainProof',
    'SESLocalMailbox',
    'SavingsPlanPurchase',
    'SecureBrowserAssociations',
    'SecurityIRCases',
    'ServerlessRepoVersions',
    'ServiceCatalogProvisioning',
    'ServiceQuotaDiscovery',
    'ServiceQuotaRequests',
    'SiteWiseAssets',
    'StandaloneAccountProfile',
    'ThinClientEnvironments',
    'TimestreamRecordLifecycle',
    'UserNotificationsDelivery',
    'VerifiedPermissionsDecision',
    'WellArchitectedMilestones',
    'XRayTraceStore',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/authorize.rs',
            'rust/crates/aws-catalog/src/authorize/compound.rs',
            'rust/crates/aws-catalog/src/authorize/roles.rs',
            'rust/crates/aws-catalog/src/authorize/tests.rs',
            'rust/crates/aws-catalog/src/detail.rs',
            'rust/crates/aws-catalog/src/detail/tests.rs',
            'rust/crates/aws-catalog/src/dispatch.rs',
            'rust/crates/aws-catalog/src/dispatch/tests.rs',
            'rust/crates/aws-catalog/src/generate.rs',
            'rust/crates/aws-catalog/src/generate/id.rs',
            'rust/crates/aws-catalog/src/generate/tests.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/lookup.rs',
            'rust/crates/aws-catalog/src/lookup/parent.rs',
            'rust/crates/aws-catalog/src/lookup/tests.rs',
            'rust/crates/aws-catalog/src/members.rs',
            'rust/crates/aws-catalog/src/members/tests.rs',
            'rust/crates/aws-catalog/src/references.rs',
            'rust/crates/aws-catalog/src/references/tests.rs',
            'rust/crates/aws-catalog/src/response.rs',
            'rust/crates/aws-catalog/src/response/render.rs',
            'rust/crates/aws-catalog/src/store.rs',
            'rust/crates/aws-catalog/src/store/read.rs',
            'rust/crates/aws-catalog/src/tags.rs',
            'rust/crates/aws-catalog/src/tags/tests.rs',
            'rust/crates/aws-catalog/src/validate.rs',
            'rust/crates/aws-catalog/src/value.rs',
        })

# EC2 shared input model
for _scope in (
    'CatalogResourceLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/effective.rs',
            'rust/crates/aws-catalog/src/effective/ec2.rs',
        })

# Catalog lifecycle and table execution
for _scope in (
    'A2IHumanLoops',
    'ACMCertificates',
    'ARCSafetyRules',
    'AWSLicenseManagerAssociations',
    'AppConfigDeployments',
    'AppFabricResources',
    'AppRunnerServiceLifecycle',
    'AuroraClusterData',
    'B2BITransformerJob',
    'BackupRecoveryPoints',
    'BeanstalkConfigurationTemplates',
    'BeanstalkEnvironmentDeployments',
    'BedrockFoundationCatalog',
    'BudgetUsageThreshold',
    'CURReportDelivery',
    'CatalogResourceLifecycle',
    'Cloud9Memberships',
    'CloudMapHTTPRegistry',
    'CloudSearchIndex',
    'CodeBuildBuildLifecycle',
    'CodeCommitGitReferences',
    'ComputeOptimizerEnrollment',
    'ConductorGroupBilling',
    'ConductorPricingMembership',
    'ConnectTaskContacts',
    'ContinuumPackageDecisions',
    'DSQLClusterPeering',
    'DataExchangeAssets',
    'DataPipelineCopyRun',
    'DataSyncExecutions',
    'DataZoneSubscriptions',
    'DeadlineTaskLifecycle',
    'DocDBClusterLifecycle',
    'ECSTaskRevisionLifecycle',
    'ECSTaskServiceLifecycle',
    'EVSEnvironments',
    'ElastiCacheSnapshotLifecycle',
    'EntityResolutionMatching',
    'EventBridgeRouting',
    'FISExperimentFault',
    'FirehoseS3Delivery',
    'GameLiftStreamsAssociations',
    'GlacierArchiveJobs',
    'GrafanaWorkspacePermissions',
    'HealthImagingImports',
    'KendraIndexDocuments',
    'KinesisStreamRecords',
    'KinesisVideoRetention',
    'LaunchWizardDeployments',
    'LexDialogLifecycle',
    'LightsailRecords',
    'M2ApplicationVersions',
    'MGNInventory',
    'MQBrokerLifecycle',
    'MWAAEnvironmentRules',
    'MacieClassificationJob',
    'ManagedBlockchainFabric',
    'ManagedFlinkApplications',
    'MarketplaceChangeSets',
    'MediaLiveSchedule',
    'MediaPackageOrigins',
    'MemoryDBClusterACL',
    'MigrationHubTracking',
    'NetworkSecurityManager',
    'OdbClusterLifecycle',
    'OutpostsSiteInventory',
    'PCSClusterLifecycle',
    'PCSQueueAssociations',
    'PersonalizePopularity',
    'PrivateCALifecycle',
    'RDSOwnedGenerationFence',
    'RDSPrivatePostgresTopology',
    'RedshiftDataStatements',
    'ResourceExplorerSearch',
    'ResourceShareInvitations',
    'SARPolicyAuthorizationTarget',
    'SESLocalDomainProof',
    'SESLocalMailbox',
    'SavingsPlanPurchase',
    'SecureBrowserAssociations',
    'SecurityIRCases',
    'ServerlessRepoVersions',
    'ServiceCatalogProvisioning',
    'ServiceQuotaDiscovery',
    'ServiceQuotaRequests',
    'SiteWiseAssets',
    'StandaloneAccountProfile',
    'ThinClientEnvironments',
    'TimestreamRecordLifecycle',
    'UserNotificationsDelivery',
    'VerifiedPermissionsDecision',
    'WellArchitectedMilestones',
    'XRayTraceStore',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/admit.rs',
            'rust/crates/aws-catalog/src/admit/tests.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/list.rs',
            'rust/crates/aws-catalog/src/list/tests.rs',
            'rust/crates/aws-catalog/src/mutation.rs',
            'rust/crates/aws-catalog/src/prepare.rs',
            'rust/crates/aws-catalog/src/prepare/create.rs',
            'rust/crates/aws-catalog/src/prepare/tests.rs',
            'rust/crates/aws-catalog/src/project.rs',
            'rust/crates/aws-catalog/src/project/hooks.rs',
            'rust/crates/aws-catalog/src/project/tags_output.rs',
            'rust/crates/aws-catalog/src/project/tests.rs',
            'rust/crates/aws-catalog/src/remove.rs',
            'rust/crates/aws-catalog/src/remove/tests.rs',
            'rust/crates/aws-catalog/src/table.rs',
            'rust/crates/aws-catalog/src/table/change.rs',
            'rust/crates/aws-catalog/src/table/tests.rs',
            'rust/crates/aws-catalog/src/tagging.rs',
            'rust/crates/aws-catalog/src/tagging/tests.rs',
            'rust/crates/aws-catalog/src/tagging/visibility.rs',
        })

# Authenticated catalog gateway and audit history
for _scope in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'CloudTrailEventHistory',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/authorize.rs',
            'rust/crates/aws-catalog/src/describe.rs',
            'rust/crates/aws-catalog/src/describe/capabilities.rs',
            'rust/crates/aws-catalog/src/describe/tests.rs',
            'rust/crates/aws-catalog/src/generate/id.rs',
            'rust/crates/aws-catalog/src/history.rs',
            'rust/crates/aws-catalog/src/history/tests.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/mutation.rs',
            'rust/crates/cli/src/server.rs',
            'rust/crates/simulator/src/catalog.rs',
            'rust/crates/simulator/src/ingress.rs',
            'rust/crates/simulator/src/lib.rs',
        })

# Catalog service validation and put
for _scope in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/checks.rs',
            'rust/crates/aws-catalog/src/checks/developer.rs',
            'rust/crates/aws-catalog/src/checks/service.rs',
            'rust/crates/aws-catalog/src/checks/translate.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/prepare.rs',
            'rust/crates/aws-catalog/src/table.rs',
            'rust/crates/aws-catalog/src/table/change.rs',
            'rust/crates/aws-catalog/src/table/tests.rs',
            'rust/crates/simulator/src/catalog.rs',
        })

# ECR and CodeConnections admission
for _scope in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'CodePipelineExecutions',
    'ECRTagMutabilitySetting',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/checks.rs',
            'rust/crates/aws-catalog/src/connections.rs',
            'rust/crates/aws-catalog/src/describe/capabilities.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/table.rs',
            'rust/crates/aws-catalog/src/table/change.rs',
            'rust/crates/cli/src/server.rs',
            'rust/crates/cli/src/startup.rs',
            'rust/crates/cli/src/startup/connections.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# B2BI native S3 and regional quota history
for _scope in (
    'AWSServiceRouting',
    'B2BITransformerJob',
    'CatalogResourceLifecycle',
    'S3Versions',
    'ServiceQuotaDiscovery',
    'ServiceQuotaRequestConsole',
    'ServiceQuotaRequests',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/Cargo.toml',
            'rust/crates/aws-catalog/src/b2bi.rs',
            'rust/crates/aws-catalog/src/b2bi/x12.rs',
            'rust/crates/aws-catalog/src/checks.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/quota.rs',
            'rust/crates/aws-catalog/src/quota/page.rs',
            'rust/crates/aws-catalog/src/quota/requests.rs',
            'rust/crates/aws-catalog/src/table.rs',
            'rust/crates/aws-catalog/src/table/tests.rs',
            'rust/crates/aws/src/buckets.rs',
            'rust/crates/aws/src/buckets/catalog.rs',
            'rust/crates/simulator/src/catalog.rs',
            'rust/crates/simulator/src/catalog/tests.rs',
            'rust/crates/simulator/src/ingress.rs',
        })

# Catalog contracts, local reads and schedule evaluation
for _scope in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'DlmScheduleEvaluation',
    'EntraApplicationGrant',
    'GlobalAcceleratorListeners',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/cron.rs',
            'rust/crates/aws-catalog/src/cron/field.rs',
            'rust/crates/aws-catalog/src/cron/tests.rs',
            'rust/crates/aws-catalog/src/dispatch.rs',
            'rust/crates/aws-catalog/src/dispatch/question.rs',
            'rust/crates/aws-catalog/src/form.rs',
            'rust/crates/aws-catalog/src/handover.rs',
            'rust/crates/aws-catalog/src/handover/tests.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/operator.rs',
            'rust/crates/aws-catalog/src/operator/files.rs',
            'rust/crates/aws-catalog/src/operator/tests.rs',
            'rust/crates/aws-catalog/src/route.rs',
            'rust/crates/aws-catalog/src/spec.rs',
            'rust/crates/cli/src/server.rs',
            'rust/crates/simulator/src/lib.rs',
        })

# Catalog container worker and interpreter state
for _scope in (
    'AppRunnerServiceLifecycle',
    'CatalogResourceLifecycle',
    'ECSTaskServiceLifecycle',
    'EKSClusterLifecycle',
    'PCSClusterLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/container.rs',
            'rust/crates/aws-catalog/src/container/logs.rs',
            'rust/crates/aws-catalog/src/container/stored.rs',
            'rust/crates/aws-catalog/src/container/tests.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/store.rs',
            'rust/crates/aws-catalog/src/store/read.rs',
            'rust/crates/simulator/src/catalog.rs',
            'rust/crates/simulator/src/catalog/program.rs',
            'rust/crates/simulator/src/catalog/program/tests.rs',
            'rust/crates/simulator/src/catalog/worker.rs',
            'rust/crates/simulator/src/lib.rs',
        })

# Authenticated local TCP port admission and lifetime
for _scope in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'DocDBClusterLifecycle',
    'ElastiCacheSnapshotLifecycle',
    'STSSessionLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/ports.rs',
            'rust/crates/aws-catalog/src/ports/tests.rs',
            'rust/crates/aws/src/sdk.rs',
            'rust/crates/aws/src/sdk/ports.rs',
            'rust/crates/aws/src/sdk/ports/tests.rs',
            'rust/crates/aws/src/sdk/sessions.rs',
            'rust/crates/cli/Cargo.toml',
            'rust/crates/cli/src/lib.rs',
            'rust/crates/cli/src/ports.rs',
            'rust/crates/cli/src/ports/budget.rs',
            'rust/crates/cli/src/ports/client.rs',
            'rust/crates/cli/src/ports/runtime.rs',
            'rust/crates/cli/src/ports/tests.rs',
            'rust/crates/cli/src/ports/tls.rs',
            'rust/crates/cli/src/server.rs',
            'rust/crates/simulator/src/access.rs',
            'rust/crates/simulator/src/catalog.rs',
            'rust/crates/simulator/src/ingress.rs',
            'rust/crates/simulator/src/ingress/ports.rs',
            'rust/crates/simulator/src/lib.rs',
        })

# Redis protocol, access and transactional data
for _scope in (
    'CatalogResourceLifecycle',
    'ElastiCacheSnapshotLifecycle',
    'MemoryDBClusterACL',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/handover.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/redis.rs',
            'rust/crates/aws-catalog/src/redis/access.rs',
            'rust/crates/aws-catalog/src/redis/access/tests.rs',
            'rust/crates/aws-catalog/src/redis/collections.rs',
            'rust/crates/aws-catalog/src/redis/collections/scores.rs',
            'rust/crates/aws-catalog/src/redis/collections/tests.rs',
            'rust/crates/aws-catalog/src/redis/command.rs',
            'rust/crates/aws-catalog/src/redis/command/tests.rs',
            'rust/crates/aws-catalog/src/redis/keyspace.rs',
            'rust/crates/aws-catalog/src/redis/login.rs',
            'rust/crates/aws-catalog/src/redis/login/document.rs',
            'rust/crates/aws-catalog/src/redis/login/tests.rs',
            'rust/crates/aws-catalog/src/redis/node.rs',
            'rust/crates/aws-catalog/src/redis/resp.rs',
            'rust/crates/aws-catalog/src/redis/resp/tests.rs',
            'rust/crates/aws-catalog/src/redis/session.rs',
            'rust/crates/aws-catalog/src/redis/session/control.rs',
            'rust/crates/aws-catalog/src/redis/session/tests.rs',
            'rust/crates/aws-catalog/src/redis/store.rs',
            'rust/crates/aws-catalog/src/redis/store/tests.rs',
            'rust/crates/aws-catalog/src/redis/store/value.rs',
            'rust/crates/aws-catalog/src/redis/store/watch.rs',
            'rust/crates/aws-catalog/src/redis/strings.rs',
        })

# ElastiCache APIs and Redis connections
for _scope in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'ElastiCacheSnapshotLifecycle',
    'STSSessionLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/checks.rs',
            'rust/crates/aws-catalog/src/elasticache.rs',
            'rust/crates/aws-catalog/src/elasticache/checks.rs',
            'rust/crates/aws-catalog/src/elasticache/checks/cache.rs',
            'rust/crates/aws-catalog/src/elasticache/checks/snapshot.rs',
            'rust/crates/aws-catalog/src/elasticache/checks/tests.rs',
            'rust/crates/aws-catalog/src/elasticache/checks/user.rs',
            'rust/crates/aws-catalog/src/elasticache/lifecycle.rs',
            'rust/crates/aws-catalog/src/elasticache/lifecycle/endpoint.rs',
            'rust/crates/aws-catalog/src/elasticache/lifecycle/tests.rs',
            'rust/crates/aws-catalog/src/elasticache/snapshots.rs',
            'rust/crates/aws-catalog/src/elasticache/snapshots/tests.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/ports.rs',
            'rust/crates/aws-catalog/src/ports/tests.rs',
            'rust/crates/aws-catalog/src/prepare.rs',
            'rust/crates/aws-catalog/src/redis/command.rs',
            'rust/crates/aws-catalog/src/redis/command/tests.rs',
            'rust/crates/aws-catalog/src/redis/resp.rs',
            'rust/crates/aws-catalog/src/remove.rs',
            'rust/crates/aws-catalog/src/table.rs',
            'rust/crates/aws-catalog/src/table/change.rs',
            'rust/crates/aws-catalog/src/tagging.rs',
            'rust/crates/aws-catalog/src/value.rs',
            'rust/crates/aws-catalog/src/value/scalar.rs',
            'rust/crates/aws-catalog/src/value/scalar/date.rs',
            'rust/crates/cli/src/ports.rs',
            'rust/crates/cli/src/ports/redis.rs',
            'rust/crates/cli/src/ports/redis/stream.rs',
            'rust/crates/cli/src/ports/redis/tests.rs',
            'rust/crates/cli/src/ports/runtime.rs',
            'rust/crates/cli/src/ports/tests.rs',
            'rust/crates/simulator/src/ingress.rs',
            'rust/crates/simulator/src/ingress/ports.rs',
            'rust/crates/simulator/src/ingress/ports/redis.rs',
            'rust/crates/simulator/src/ingress/ports/redis/tests.rs',
            'rust/crates/simulator/src/lib.rs',
        })

# MemoryDB clusters, ACLs, users and local Redis
for _scope in (
    'AWSServiceRouting',
    'CatalogResourceLifecycle',
    'MemoryDBClusterACL',
    'STSSessionLifecycle',
):
    if _scope in REQUIRED_SOURCE_SCOPES:
        REQUIRED_SOURCE_SCOPES[_scope].update({
            'rust/crates/aws-catalog/src/checks.rs',
            'rust/crates/aws-catalog/src/lib.rs',
            'rust/crates/aws-catalog/src/memorydb.rs',
            'rust/crates/aws-catalog/src/memorydb/acl.rs',
            'rust/crates/aws-catalog/src/memorydb/acl/change.rs',
            'rust/crates/aws-catalog/src/memorydb/acl/describe.rs',
            'rust/crates/aws-catalog/src/memorydb/acl/tests.rs',
            'rust/crates/aws-catalog/src/memorydb/checks.rs',
            'rust/crates/aws-catalog/src/memorydb/cluster.rs',
            'rust/crates/aws-catalog/src/memorydb/cluster/document.rs',
            'rust/crates/aws-catalog/src/memorydb/cluster/tests.rs',
            'rust/crates/aws-catalog/src/memorydb/cluster/validate.rs',
            'rust/crates/aws-catalog/src/remove.rs',
            'rust/crates/aws-catalog/src/table.rs',
            'rust/crates/cli/src/ports/redis.rs',
            'rust/crates/cli/src/ports/runtime.rs',
            'rust/crates/simulator/src/ingress/ports/redis.rs',
            'rust/crates/simulator/src/ingress/ports/redis/iam.rs',
            'rust/crates/simulator/src/ingress/ports/redis/tests.rs',
        })
