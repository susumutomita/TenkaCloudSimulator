# Go単一バイナリの設計

委譲先の CloudFormation でロールがスタックを変更する際、`iam.policy-conditions` が有効なら変更操作自体の `aws:RequestedRegion` を署名対象リージョンで評価する。対象の操作と元のリソース範囲を維持し、判定できない拒否条件があれば操作の許可を追加しない。子リソースの評価とは分離する。

RDS の Query API ではインスタンスとクラスタの設定、スナップショット、パラメーターグループ、イベントを扱えます。認証付きのループバックで `--rds-private-postgres-topology` を指定すると、明示的に非公開とした単体の PostgreSQL の配置を EC2 の保存情報と照合します。この設定だけでは PostgreSQL は起動しません。Rust 版 CLI の Aurora SQL Data API は未対応です。

Rust 版 CLI では CloudFormation から `AWS::RDS::DBSubnetGroup` を作成・削除できます。同じスタック内の VPC に、2 つ以上のアベイラビリティーゾーンにまたがるサブネットを宣言してください。DB インスタンスには同じスタックの EC2 インスタンスが必要で、その仮想マシンが PostgreSQL 15 を動かします（[スタックのデータベース](../aws-rds.md#a-database-in-a-cloudformation-stack)）。

EC2 の起動スクリプトをオフラインで取り出すには、`rust/` で `cargo run --locked -p tenkacloud-simulator --example stack-user-data -- STACK TEMPLATE [Parameter=Value ...]` を実行します。公開 AMI のパラメーターはローカルで解決し、復号した UserData を実行せずに標準出力に書きます。

認証付きのループバックでは、DocumentDB クラスタとそのインスタンスが利用可能になると、クラスタの接続先に MongoDB クライアントから TLS で接続できます。演習用のアクセスキー ID とシークレットを使い、接続先のローカル CA で証明書を検証してください。接続には対象クラスタの `rds:ModifyDBCluster` 権限が必要です。エンジンが 8.0.2 より古い場合は `retryWrites=false` を指定します。

認証を有効にしてループバックで起動した Rust 版 CLI では、`GET /_simulator/v1/local-ports` でポート一覧、`GET /_simulator/v1/local-ports/ca.pem` で公開 CA 証明書を取得できます。Redis または Valkey を使う ElastiCache のクラスターとレプリケーショングループ、および MemoryDB クラスターには、一覧のポートから Redis クライアントで接続できます。ElastiCache と open-access の MemoryDB ではパスワードにシミュレーターのトークンを指定します。独自の ACL を使う MemoryDB では IAM ユーザー名と署名付きの接続トークンを指定します。TLS 接続ではこの接続に限ってローカル CA を指定します。

運営者の PATH に Git がある場合、`--code-connection demo=https://example.invalid` を指定すると、作成時または再起動時に GitHub 接続 `demo` が AVAILABLE になります。この処理ではリポジトリを取得しません。

Rust 版のネイティブ CLI は、設定済みの所有者（`--cloud-storage-owner`）とプロジェクト（`--gcp-project`、`--gcp-project-number`）に、Google Cloud と Azure の次の部分も提供します。それぞれ Cargo の feature で選びます。Google Cloud のサービスを外したビルドは、その要求に 501 を返します。

- `gcp-storage`: `/_simulator/providers/gcp/storage/v1` でバケットとオブジェクトの11操作に対応します。アップロードは `media`、`multipart`、`resumable` で、1オブジェクト 1 MiB までです。バッチ要求、Google の認証情報、IAM には対応しません。
- `gcp-pubsub`: トピック、サブスクリプション、スナップショットの21操作に対応します。スナップショットのラベルは作成時に保存し、`updateMask=labels` で置換・消去できます。トピック別の一覧は同じ名前で再作成したトピックを区別し、所属するサブスクリプションとスナップショットの名前を返します。トピックとサブスクリプションのラベル、トピックの変更、サブスクリプションの切り離しは未対応です。
- `gcp-catalog`: [Google Cloud サービスカタログ](../gcp-catalog.md)の43 API、確認済みの790操作のすべてに対応します。AlloyDB、BigLake、Dataplex、Cloud Logging、Secure Web Proxy などです。応答、上限、権限は Go 版と同じです。API が持つ範囲で `etag`、`requestId`、`validateOnly`、`updateMask`、ページ、オペレーションを使えます。保存するのは設定だけで、データベース、ジョブ、ネットワークは動きません。
- `gcp-trace`、`gcp-errorreporting`、`gcp-dns`、`gcp-profiler`: [Cloud Trace](../gcp-trace.md) v1、[Error Reporting](../gcp-error-reporting.md)（元のログを含む）、Cloud DNS v1、[Cloud Profiler](../gcp-profiler.md) のうち、Go 版が提供する操作のすべてに対応します。
- `gcp-licensemanager`: `--enable-license-manager` で一度起動すると、[License Manager](../gcp-license-manager.md) の8操作に対応します。製品は `office-2021` と、`--license-manager-product` で指定したものです。
- `gcp-universalledger`: `--universal-ledger-operator-key-file` で一度起動すると、[Universal Ledger](../gcp-universal-ledger.md) の7メソッドに対応します。取引の種類、署名の検証、上限は Go 版と同じで、保存済みの台帳は両方の版で読めます。
- `gcp-firebasestorage`: `--enable-firebase-storage` で一度起動すると、[Firebase Storage](../gcp-firebase-storage.md) の4操作に対応します。
- `gcp-earthengine`: [Earth Engine](../gcp-earth-engine.md) のうち、Go 版が提供する13操作と22アルゴリズムのすべてに対応します。画像は `gcp-storage` の GeoTIFF から読み込みます。統計値とピクセルのバイト列は Go 版と同じです。
- `gcp-mediacdn`: [Media CDN](../gcp-media-cdn.md) のサービス、オリジン、キーセットの16操作と、ローカルの配信パスに対応します。配信はルート、署名付き要求、範囲指定、キャッシュを扱い、キャッシュは再起動で空になります。
- `gcp-kms`: Go 版が提供する [Cloud KMS](../gcp-kms.md) の24操作のすべてに対応します。計算には Go の標準ライブラリの代わりに OpenSSL を使います。鍵と暗号文は、どちらの版で作ったものも、もう一方で使えます。
- `gcp-secretmanager`: [Secret Manager と Parameter Manager](../gcp-secret-manager.md) の24操作と11操作に対応します。鍵の材料と秘密の値は、Go 版と同じように、状態ファイルに暗号化せずに置きます。
- `gcp-privateca`: Go 版が提供する [Certificate Authority Service](../gcp-certificate-authority-service.md) の30操作のすべてに対応します。計算には Go の標準ライブラリの代わりに OpenSSL を使います。どちらの版で作った認証局も、もう一方で署名を続けられます。DER として正しくない署名要求を断る文だけは、Go 版と違います。
- `gcp-batch` は構成済みの所有者に、保存済み [Batch](../gcp-batch.md) ジョブとタスクの一覧・詳細、操作履歴の照会を提供します。実行中のタスクがない場合、待機中のジョブは取消・削除、終了済みのジョブは削除できます。状態と操作履歴を同じトランザクションで保存します。ジョブ応答には保存したスクリプト本文を含め、環境変数など未対応の設定がある場合は該当ジョブまたは一覧ページ全体を 501 にします。作成とワーカーが必要な変更は 501 とし、スケジュールや実行は行いません。
- `gcp-bigquery` は、構成済みプロジェクトの所有者向けに [BigQuery](../gcp-bigquery.md) のデータセットとテーブルのメタデータを SQLite に保存します。それぞれ `insert`、`get`、`list`、`patch`、`delete` に対応し、説明、ラベル、互換性のあるスキーマを更新できます。型付きのローカル行は `tabledata.insertAll` で追記し、`tabledata.list` でページ単位に読み取れます。行単位の更新・削除、クエリ、ジョブ、行を含むテーブルの削除は未対応です。
- `gcp-bigtable`: [Bigtable](../gcp-bigtable.md) のうち、Go 版が提供する30操作のすべてに対応します。Admin API v2 はインスタンス、クラスタ、アプリプロファイル、テーブル、ガベージコレクションの規則を持つ列ファミリー、`dropRowRange`、オペレーションを扱います。Data API v2 はフィルタ付きの行の読み取り、行キーの標本、`checkAndMutateRow` と `readModifyWriteRow` を含む行の変更を扱います。
- `gcp-dataflow`: [Dataflow](../gcp-dataflow.md) v1b3 のうち、Go 版が提供する15操作のすべてに対応します。従来型テンプレート Word_Count のジョブは、Cloud Storage のオブジェクトの単語を実際に数え、結果を Cloud Storage に書きます。プログラムの停止で途切れたジョブは、次の起動のあとにもう一度実行します。
- `gcp-workflows`: [Workflows](../gcp-workflows.md) と Workflow Executions のうち、Go 版が提供する17操作のすべてに対応します。ワークフローは標準ライブラリ、再試行、並列ステップ、待機を含めて実際に動き、再起動のあとも続きから進みます。ワークフローからの HTTP 要求、コネクタ、コールバックには対応しません。Dataflow と Workflows は WebAssembly 版には入りません。
- `azure-resource-groups`: リソースグループの一覧、取得、作成、タグ付け、削除に対応します。削除できるのは空のグループだけです。リソースが残るグループには Rust 版は 501 を返します。Go 版は中のリソースも削除します。
- `azure-queue`: `/_simulator/providers/azure-queue/tenkacloudlocal` で Queue Storage の8操作に対応します。キューの作成と削除、メッセージの登録、取得、確認、更新、削除、全消去です。キューのメタデータと一覧には対応しません。
- `azure-table`: `/_simulator/providers/azure-table/tenkacloudlocal` で Table Storage の10操作に対応します。テーブルの作成、一覧、削除と、エンティティの登録、取得、検索、更新、結合、削除を扱います。絞り込み、ページ、ETag、100件までの変更セットも使えます。
- `azure-blob`: `/_simulator/providers/azure/tenkacloudlocal` で [Azure Blob Storage](../azure-blob.md) のコンテナーと Blob の9操作に対応します。条件付き要求、範囲指定、MD5 と CRC64、接頭辞と続きの印による一覧、削除を扱います。
- `azure-appconfig`: [Azure App Configuration](../azure-app-configuration.md) の14操作すべてに対応します。キーと値、ラベル、ロック、変更履歴、スナップショットを扱います。
- `azure-keyvault`: [Azure Key Vault](../azure-key-vault.md) のシークレットとソフトウェア鍵の28操作に対応します。値は暗号化せずに保存するので、ダミーの値だけを使ってください。

Azure のこれらのサービスはシミュレーターのトークンで使います。共有キーと SAS には対応しません。追加の StorageV2 アカウントには、Azure ARM と Blob、Queue の各機能が必要です。

Linux と macOS の Rust 版は、合成 Microsoft Entra のコマンド [`entra-graph`](../azure-entra-graph.md)、[`entra-saml`](../azure-entra-local-saml.md#run-with-an-existing-service-provider)、[`entra-verification-fixture`](../azure-entra-verification-fixture.md) も動かします。`local-sso` と `local-saml-setup` には Go 版が要ります。

Rust 版のネイティブ CLI は、Cargo の feature `vmware-cloud` と `--vmware-cloud-owner` により、[VMware Cloud on AWS](../vmware-cloud-on-aws.md) の17操作とトークンの交換を Go 版と同じように提供します。SDDC、クラスター、ホストは設定として保存するだけで、ESXi も vSphere も動きません。

Rust 版のネイティブ CLI で `gcp-cloudscheduler` を有効にすると、設定済みプロジェクトの所有者が Cloud Scheduler v1 の地域一覧（`projects.locations.list`）と個別取得（`projects.locations.get`）を利用できます。`GET /_simulator/providers/gcp/cloudscheduler/v1/projects/{project}/locations` で一覧を取得し、末尾に `/{locationId}` を付けると1地域を取得できます。対象は `asia-northeast1`、`europe-west1`、`us-central1`、`us-east1`、`us-west1` です。一覧は ID 順で、`pageSize`（上限500件）と `pageToken` に対応します。ジョブの管理・実行とコンソールからの利用は未対応です。

Rust 版では `/_simulator/v1/capabilities` の `services.catalog.enabledOperations` と `services.catalog.unavailableOperations` に、実行対象と未対応の操作をサービス別に示します。未対応の処理が必要な要求には HTTP 501 を返します。SDK の資料には未対応の操作も掲載しています。全モデルを登録した AWS カタログでは、資料と同じモデル一覧を `services.catalog.services` に返します。対応操作のないモデルは `operations` を 0 とし、`enabledOperations` には追加しません。一部のモデルだけを登録した構成では、従来どおり対応操作があるモデルだけを一覧に載せます。

Rust 版の Nova Act は名前と説明を持つ定義を作成、取得、一覧表示できます。実行レコードがある定義の削除には HTTP 501 を返します。エクスポート、ワークフロー実行、セッション、アクトには対応していません。WorkSpaces Web の `TagResource` はポータルのラベルだけを保存します。設定が関連付けられたポータルの削除には HTTP 501 を返します。ポータルは未完成のままで、ブラウザーセッションは提供しません。

Rust 版の WorkSpaces はイメージ参照とカスタムバンドルの登録、一覧、未使用時の削除に対応します。イメージはシミュレーターの時計で 2 秒後に利用可能になります。実データのコピーやデスクトップの作成は行いません。WorkSpace が参照するバンドルの削除は HTTP 501 です。Compute Optimizer はリージョンごとの Active と Inactive を保存し、同じ状態への更新では時刻を維持します。メンバー登録とインスタンス推奨には対応していません。

Rust 版の Lex V2 Models は、保存済みボットの番号付きバージョンを一覧表示し、未使用のバージョンを削除できます。エイリアスが参照するバージョンの削除は HTTP 412、参照確認を省く指定は HTTP 501 です。既存のレコードを対象とし、ボットのビルドや実行は行いません。

Rust 版の AWS Cloud Map では、ローカルの HTTP 名前空間を作成、取得、一覧表示、説明更新、削除できます。名前空間の操作記録と再試行用の記録は 24 時間保持します。タグは作成後に別途設定してください。GetService は保存済みの HTTP サービスを ID または ARN で取得します。サービスの書き込みと一覧、DNS、インスタンス操作は未対応です。

Rust 版の Application Auto Scaling は、同一リージョンに保存済みの DynamoDB の対象、追跡ポリシー、予定の定義を読み取ります。1 ページ（最大 50 件）を超える結果や継続トークン付きのリクエストには HTTP 501 を返します。ロールの作成、予定の実行、容量変更は行いません。

Rust 版の IoT SiteWise では、プロパティのないローカルの資産モデルと資産を作成、取得、一覧表示、削除できます。作成から 2 秒で有効になり、モデルの階層に沿って親子の関連付け、解除、一覧表示ができます。作成時のタグ、プロパティ定義、プロパティ値の操作は未対応です。プロパティ値が保存済みの資産の削除には HTTP 501 を返します。
Rust 版の Fraud Detector は既存のイベント型に検出器とモデルの定義を保存します。下書きは保存済みのルール版を参照し、式の評価、モデルの有効化、予測は行いません。Backup は復旧ポイントのない保管庫、プラン、保存済みの版を読み取り、ローカルの保管庫とプランのタグを扱います。復旧ポイントの集計や署名付き継続トークンが必要な場合は HTTP 501 を返します。

AWS を有効にしたネイティブ Rust 版は、次のサービスで Go 版と同じ操作をすべて扱います。リンク先の説明は両方に当てはまります。

- [AWS IoT Core](../aws-iot-core.md)：`iot` と `iot-data`。`/mqtt` の WebSocket で MQTT 3.1.1 に接続でき、トピックルールとそのアクション、`iot-jobs-data` を含む [Device Management](../aws-iot-device-management.md)、[Device Defender](../aws-iot-device-defender.md) も使えます。ルールから AWS IoT Wireless の機器へはまだ送れません。
- [AWS IoT FleetWise](../aws-iot-fleetwise.md)（運営者が渡すテレメトリーを含む）と [AWS IoT TwinMaker](../aws-iot-twinmaker.md)。
- [AWS DevOps Agent](../aws-devops-agent.md)、[Incident Manager](../aws-incident-manager.md)（`ssm-incidents` と `ssm-contacts`）、`--continuum-package-file` を使う [AWS Continuum](../aws-continuum.md)。
- [Cost and Usage Reports](../cost-usage-reports.md)（S3 への配信を含む）とごみ箱（`rbin`）。
- [Amazon WorkMail](../aws-workmail.md) と [Amazon Q Business](../aws-qbusiness.md)。チャットには、手元のバックエンドと、説明にある `--bedrock-model` が必要です。バックエンド、時間の上限、同時に動かす数は Bedrock Runtime と共通です。
- [Amazon Lightsail](../aws-lightsail.md) と [AWS Outposts](../aws-outposts.md) の記録。
- [Amazon MQ](../aws-mq.md)、CQL のポートを持つ [Amazon Keyspaces](../aws-keyspaces.md)、[S3 Glacier](../aws-glacier.md)、[Aurora DSQL](../aws-aurora-dsql.md)、[Aurora](../aws-aurora.md) の RDS Data API、[AWS Data Exchange](../aws-data-exchange.md)、Timestream のクエリー。
- FHIR のエンドポイントを持つ [AWS HealthLake](../aws-healthlake.md)、[Amazon Personalize](../aws-personalize.md)、固定版の Python インタープリターでエージェントを動かす [Bedrock AgentCore](../aws-bedrock-agentcore.md)。

AWS を有効にしたネイティブ Rust 版は、MediaTailor のソースロケーションを保存します。`CreateSourceLocation` と `UpdateSourceLocation` はセグメント配信設定名の重複を拒否します。ソースと既定の配信先の URL は `http://` または `https://` で始めます。個別のセグメント配信先には `/` で始まるパスも使えます。作成時は `aws:` で始まるタグキーを拒否します。設定は `DescribeSourceLocation` と `ListSourceLocations` で確認できます。指定 URL への接続や再生セッションの提供は行いません。

AWS を有効にした Rust CLI は、Network Manager の既存のグローバルネットワークで `CreateDevice`、`UpdateDevice`、`GetDevices` によるデバイス情報の作成・更新・一覧取得に対応する。`SiteId` を指定したサイトへの配置は拒否し、実機への接続は行わない。

AWS を有効にしたネイティブ Rust 版は、IVS Chat のルーム、ログ設定、タグを管理します。`CreateRoom` と `CreateLoggingConfiguration` でタグを付けるには `ivschat:TagResource` の許可も必要です。作成時または `UpdateLoggingConfiguration` で出力先を指定する場合は、S3、CloudWatch Logs、Firehose から1つだけ選びます。タグキーの先頭に `aws:` は使えず、キーと値に制御文字は使えません。チャット接続、トークン発行、ログ転送には対応しません。

AWS を有効にしたネイティブ Rust 版では、AWS App Mesh の設定をローカルに保存します。メッシュは `CreateMesh`、`DescribeMesh`、`ListMeshes`、`DeleteMesh`、配下の仮想サービスは `CreateVirtualService`、`DescribeVirtualService`、`ListVirtualServices`、`UpdateVirtualService`、`DeleteVirtualService` で管理できます。仮想サービスの作成・更新で `spec.provider` に null 以外を指定すると `BadRequestException` を返します。DNS 名前解決、Envoy への設定配信、トラフィック転送は行いません。

AWS を有効にしたネイティブ Rust 版は、MediaPackage v2 のチャネルグループ、チャネル、タグを管理します。`CreateChannel` の既定入力は HLS です。作成時と `UpdateChannel` による更新時に設定を検査し、変更後に `MQCSInputSwitching` または `PublishMQCS` が有効になる場合は CMAF 入力を要求します。設定だけを保存し、取り込み URL やオリジンエンドポイントの発行、映像の配信は行いません。

Rust 版のネイティブ CLI で `gcp-telcoautomation` を有効にし、起動ごとに `--enable-telco-automation` を指定すると、設定済みプロジェクトの所有者がコンソールセッション外で公開ブループリントを読み取れます。対象地域は `us-central1` と `europe-west1` です。`GET /_simulator/providers/gcp/telcoautomation/v1/projects/{project}/locations/{location}/publicBlueprints` で一覧を取得し（`ListPublicBlueprints`）、末尾に `/local-example` を付けて個別に取得します（`GetPublicBlueprint`）。Rust 版はこの2操作のみ対応し、編集・承認・リビジョン操作には対応していません。

Rust の AWS カタログでは IVS RealTime の設定16操作を扱う。CreateEncoderConfiguration、CreateStorageConfiguration、CreateStage、TagResource は予約済みタグと制御文字を検査し、CreateStage は参加者トークンの要求を拒否する。共通処理は各設定の取得・一覧・削除と UpdateStage、UntagResource、ListTagsForResource を担う。リージョンごとに各種類を最大20件保存する。S3 へのアクセス、トークン発行、メディア用エンドポイントの提供、配信、録画は行わない。取り込み設定、公開鍵、参加者とその複製、セッション、合成処理は未対応。

AWS を有効にした Rust CLI は Amazon MSK の公開 56 操作のうち 12 操作に対応します。プロビジョンドクラスターとカスタム設定の作成・取得・一覧・削除、設定リビジョン 1 の取得、クラスターのタグの追加・削除・一覧です。同じアカウントとリージョンで Kafka バージョンが適合する設定を作成時に関連付けられます。参照中の設定は削除できません。クラスターは `CREATING` のままで、ブローカー起動、ネットワークインターフェイス作成、メッセージ送受信は行いません。Serverless、V2、更新操作は未対応です。

AWS を有効にした Rust CLI は、RTB Fabric の公開 27 操作のうち、両ゲートウェイの管理 10 操作、リンクの管理 7 操作、タグの管理 3 操作に対応します。リンクの両側を同じトランザクションで作成・承認・拒否・削除し、タグ、属性、ログ設定は各側で別々に保持します。未回答の要求は 7 日経過後の参照時に `FAILED` となります。ゲートウェイはリンクを削除してから削除します。入札リクエストの転送、ネットワークインターフェイスの作成、外部リンク、モジュールフローには対応しません。

Rust CLI の Timestream Write はデータベースとテーブルの作成・詳細取得・一覧・更新・削除、TagResource、UntagResource、ListTagsForResource の管理13操作と WriteRecords の計14操作を扱う。ListTables は DatabaseName が必須。WriteRecords は単一測定値のレコードをローカルに保存する。上限は1回100件、テーブル128件、チーム1024件。同じ型でより大きいバージョンを指定すると上書きする。WriteRecords と UpdateTable は期限切れを除去し、UpdateTable は同じトランザクションで残ったレコードの期限を再計算する。保持期間の既定値はメモリ6時間、磁気ストア73000日。KMS と磁気ストア書き込みの設定はローカル保存のみで、KMS 呼び出し、外部配信、DescribeEndpoints、クエリ、バッチロードは未対応。署名付き SDK は未検証。

Rust CLI の Athena はワークグループとデータカタログの作成・取得・一覧・更新・削除、TagResource、UntagResource、ListTagsForResource の計13操作を扱う。ワークグループの更新は状態と説明に限る。過去45日以内の実行履歴が残るワークグループの削除には RecursiveDeleteOption が必要。カタログのパラメータと出力先はローカル設定として保存する。フェデレーテッドカタログ、外部リソースの作成、クエリ実行・結果取得・実行履歴一覧、外部ストレージへの接続は未対応。署名付き SDK は未検証。

Rust CLI の EventBridge Schemas はカスタムレジストリ、スキーマ、版、タグの管理16操作を扱う。JSON オブジェクトをローカル保存し、OpenApi3 では openapi が 3.x であることを確認する。内容または型が変わったときだけ新版を作る。現行版を削除すると残った最新の版に戻り、削除済み番号は再利用しない。SearchSchemas は名称・説明・現行の内容にすべての検索語を含むものを返す。上限はリージョンごとにレジストリ10件、レジストリごとにスキーマ100件、スキーマごとに100版、保存文書ごとにメタデータ込み64 KiB。AWS 提供レジストリ、イベント検証、検出、コードバインディング、エクスポート、リソースポリシーは未対応。署名付き SDK は未検証。

Rust CLI の Oracle Database@AWS（ODB）はローカルの設定管理21操作を扱う。ODB ネットワークと Exadata 基盤の作成・取得・一覧・更新・削除、VM クラスタと Autonomous VM クラスタの作成・取得・一覧・削除、タグ管理3操作が対象。クラスタは同一リージョンのネットワークと基盤を参照し、比較可能なゾーン名・ID の一致を確認する。上限はリージョン・種別ごとに10件。OCI 基盤、データベース、リスナー、ネットワーク接続は作成せず、状態は FAILED と表示する。クラスタ更新、マネージドサービスへのアクセス、ピアリング、オンボーディングは未対応。署名付き SDK は未検証。

ネイティブ Rust CLI で AWS Amplify を有効にすると、リージョンごとのアプリとブランチの設定を SQLite に保存します。アプリとブランチの作成、取得、一覧、更新、削除とタグの追加・削除・一覧に対応します。上限はリージョンごとにアプリ25件、アプリごとにブランチ50件です。アプリを削除する前にブランチをすべて削除してください。`CreateApp` と `CreateBranch` は自動ブランチ作成設定も含めて `basicAuthCredentials` の指定と `enableBasicAuth=true` を `BadRequestException` で拒否します。リポジトリへの接続、ビルド、デプロイ、ホスティング、ドメインの作成は行いません。

Rust 版の BCM Data Exports は定義をローカルに保存し、CreateExport、GetExport、ListExports、UpdateExport、DeleteExport、TagResource、UntagResource、ListTagsForResource に対応する。UpdateExport は定義全体を置き換え、省略した Description を削除し、一覧の ExportName を更新する。Export 内の ExportArn は指定先と一致する必要がある。クエリは先頭の SELECT と後続の語の有無を確認し、文字列として保存する。クエリ実行、定期更新、S3 通信は行わない。GetExecution、ListExecutions、GetTable、ListTables は未対応。

Rust 版の AWS Resource Groups は CreateGroup、GetGroup、UpdateGroup、DeleteGroup、ListGroups、Tag、Untag、GetTags に対応する。名前または ARN は Group で指定する。GetGroupQuery と UpdateGroupQuery は作成時に保存した TAG_FILTERS_1_0 の照会条件を取得・置換する。対象は AWS::ECR::Repository のタグキーと値各1個の完全一致に限る。ListGroupResources は未接続で、所属リポジトリは返さない。その他の照会種別、明示的な所属変更、検索、サービス設定、タグ同期は未対応。

Rust 版の AWS B2B Data Interchange はプロファイル、取引機能、変換設定、取引先の作成・取得・一覧・更新・削除と、ARN によるタグの追加・削除・一覧に対応する。取引先の作成には取引機能が1件以上必要で、更新時に capabilities を省略すると既存の関連付けを保持する。マッピングと S3 の場所は設定として保存し、参照先にはアクセスしない。変換ジョブの実行・取得、マッピングの生成、変換・マッピング・構文解析のテストは未対応。

Rust 版の EventBridge はカスタムイベントバスの CreateEventBus、DescribeEventBus、ListEventBuses、UpdateEventBus、DeleteEventBus に対応する。既存ルールは DescribeRule、ListRules、EnableRule、DisableRule で保存状態を取得・変更できる。TagResource、UntagResource、ListTagsForResource の対象はバスとルールに限る。DeleteRule は Go 版のターゲット表を削除と同じトランザクションで読み、宛先がないと確認できた場合に限り既存ルールを削除する。CreateArchive と UpdateArchive は任意指定のパターンを検査して定義を保存し、DescribeArchive、ListArchives、DeleteArchive で取得・一覧・削除できる。イベントは収集しない。デフォルトバス、ルールの作成、ターゲット操作、パターン試験、イベント送信は未対応。状態変更でルールは実行しない。

Rust 版の Resilience Hub は復旧目標の CreateResiliencyPolicy、DescribeResiliencyPolicy、ListResiliencyPolicies、UpdateResiliencyPolicy を扱う。policy を指定する場合は Software、Hardware、AZ の目標をすべて含める。説明のみ変更した場合は既存の目標を保持する。削除、独立したタグ操作、アプリ管理、評価は未対応。

Rust 版のネイティブ CLI は CodeConnections のメタデータ操作12件と、`/_simulator/providers/gcp/sqladmin/v1` で Cloud SQL Admin v1 の9操作を扱います。`--code-connection name=https://example.invalid` は複数指定でき、指定した名前の GitHub 接続をローカルで利用可能にします。外部接続は行わず、トークンファイルの指定には対応しません。

標準のネイティブ Rust CLI は `azure-arm` を有効にし、`/_simulator/providers/azure-arm` でレビュー済み Azure Resource Manager カタログの構成記録を扱います。認証済みのローカルサブスクリプション所有者のみが、指定の API バージョンでリソースグループ、Log Analytics ワークスペース、ARM テンプレートなどの対応する操作を実行できます。ローカルの StorageV2 アカウントと既定サービスの設定は ARM に保存します。コンテナーとキューは Blob・Queue の保存処理を共有し、作成・削除を同じ SQLite トランザクションで確定します。実ネットワーク、実ワークロード、秘密情報、実 Azure 呼び出しはありません。対応操作は実行中の機能一覧および [Azure ARM カタログ](../azure-catalog.md) を確認してください。

移植中の Rust 版では、ネイティブビルドで `console` と対象のプロバイダーを有効にすると、認証後に参照専用の JSON を取得できます。`GET /_simulator/v1/catalog/aws` には `aws`、`GET /_simulator/v1/catalog/gcp` には `gcp`、`GET /_simulator/v1/catalog/azure` には `azure` が必要です。カタログは Go 版の API を説明しており、掲載された操作の中には Rust 版で未実装のものがあります。実行可能な範囲は対象ビルドの `GET /_simulator/v1/capabilities` と [移植の検証結果](https://github.com/susumutomita/TenkaCloudSimulator/issues?q=label%3Arust-port) で確認してください。 認証後、登録済みの経路に GET 以外のメソッドでアクセスすると 405 を返します。このカタログの処理は wasm32 では登録しません。

標準のネイティブ Rust CLI の `sakura` は、`--enable-sakura-disks` と環境・プロジェクト・ゾーン・所有者の設定がそろった場合に設備とプランを読み取ります。コンソール外の認証済み所有者に限り、[公開のローカル目印](../sakura.md)も必要です。`/_simulator/providers/sakura/cloud/zone/{zone}/api/cloud/1.1` 配下の `region`、`zone`、`product/disk`、`product/server` は GET で一覧、末尾に `/{id}` を付けて詳細を取得できます。`sakuraDirectory` に掲載する8操作です。検索はパーセント符号化した JSON でページ、フィールド条件、ID・Name 順（ゾーンでは Region.ID 順も可）、Include・Exclude を指定でき、上限は100項目・8192バイトです。継続接続での生 JSON、比較演算子、ディスクやサーバーの実体、VM 実行は未対応です。

Rust 版のネイティブ CLI で `gcp-appengine` を有効にすると、[App Engine](../gcp-appengine.md) Admin v1 の Go 版と同じ22操作に対応し、デプロイした Python 3.12 のバージョンを、トラフィックの配分とファイアウォールを通して実行します。デプロイ元を読むため `gcp-storage` も有効になります。Go 版は App Engine 専用の Python 実行環境を持ちますが、Rust 版は Python を使うすべてのサービスで実行環境を共有します。

AWS を有効にしたネイティブ Rust 版は、認証後の `GET /_simulator/v1/capabilities` の `services.iam` に IAM の 35 操作と組み込み管理ポリシーを表示する。アクセスキーはメタデータのみで、認証には使えない。

ネイティブ Rust 版の AWS Account Management は、単独アカウントの7操作に対応する。`GetAccountInformation` と `PutAccountName`、`GetContactInformation` と `PutContactInformation` はチーム DB の既存の `aws_account_profile` をリージョン間で共有する。作成日時が不明な旧 DB では日時を省く。主連絡先が未設定なら `ResourceNotFoundException` を返し、更新時は省略した任意項目を含めて全体を置き換える。`PutAlternateContact`、`GetAlternateContact`、`DeleteAlternateContact` は BILLING、OPERATIONS、SECURITY ごとに1件ずつ保存する。アカウント ARN と種類別の旧 ARN の既存の認可判定を使い、明示的な拒否を優先する。組織用の `AccountId` 指定、プライマリメール操作、リージョン管理には対応せず、通知や電話も行わない。

ネイティブ Rust 版の MediaConvert はオンデマンドキュー、ジョブテンプレート、プリセットをリージョン別に SQLite に保存し、作成・取得・一覧・更新・削除に対応する。既定のシステムキュー Default は読み取り専用。キューの件数はローカルの未処理レコードから集計する。テンプレートは既存キューの ARN を参照でき、テンプレートとプリセットの一覧は Category で絞り込める。GetJob は保存済みジョブのメタデータを ID で取得する。タグ、予約キュー、ポリシー操作、ジョブの投入・一覧・検索・キャンセル、メディア変換は未対応。

ネイティブ Rust 版の CodeGuru Profiler はグループ設定とタグをリージョン別に SQLite に保存する。グループは作成・取得・一覧・更新・削除に対応する。ListProfilingGroups は includeDescription の指定にかかわらず名前と詳細の両方を返す。取得・一覧・更新では保存済みのエージェント時刻があれば応答に含める。エージェントは実行せず、ConfigureAgent、PostAgentProfile、ListProfileTimes、GetProfile は未対応。

ネイティブ Rust 版の Amazon IVS 低遅延 API は、再生制限ポリシーの作成・取得・一覧・更新・削除、録画設定の作成・取得・一覧・削除、タグの追加・削除・一覧をローカル SQLite で扱う。GetChannel、BatchGetChannel、ListChannels は既存チャンネルの参照に限る。録画先はバケット名のみを保存し、S3 には接続しない。実録画・配信、チャンネルの作成・変更・削除、キー管理、ストリームセッションは未対応。IVS RealTime は別サービスである。

AWS を有効にしたネイティブ Rust 版は、次の個別サービスを Go 版と同じ保存形式で扱う。AWS KMS は対称鍵、エイリアス、権限付与、削除予約の17操作。鍵を読むロールは署名付きの DescribeKey を使える。削除予約の期限が停止中に過ぎた鍵は、起動時に消す。Secrets Manager はシークレット、版、ステージの9操作。AWS Support はケース、連絡、添付の7操作で、受け付ける署名は `TCSIM` で始まるローカルの鍵と us-east-1 の組だけとする。CodeCatalyst は `--codecatalyst-fixture` でチームのデータベースに1回だけ取り込んだスペースとプロジェクトの11操作。認証された本人と選ばれた本人が両方ともローカルの運営者のときだけ答える。CodeStar Notifications は、保存済みのルールの一覧と削除の2操作だけで、作成、更新、詳細は CodeCommit が Rust 版に入るまで HTTP 501 を返す。Support と CodeCatalyst の画面は、認証を有効にし、範囲を限った画面のセッションではないときだけ案内する。

Rust 版の Amazon Chime SDK Identity はアプリインスタンスの作成・取得・一覧・更新・削除と、配下の利用者の作成・取得・一覧・削除を提供する。既存のチーム DB でリージョンごとに最大25インスタンス、各インスタンスに最大10万件の利用者を保存する。作成時のメタデータは UTF-8 で1,024バイトまで。同じ利用者作成要求を再送すると同じ ARN を返し、親を削除すると配下の利用者も削除する。利用者一覧は作成順で最大50件ずつ返す。サインイン、メッセージ送信、利用者の更新や期限設定、作成時のタグ、管理者、ボット、プッシュ通知先には対応しない。

AWS を有効にしたネイティブ Rust 版は Route 53 REST/XML 2013-04-01 の CreateHostedZone、GetHostedZone、ListHostedZones、DeleteHostedZone、ChangeResourceRecordSets、ListResourceRecordSets、GetChange、TestDNSAnswer に対応する。公開ゾーンをローカル SQLite に保存し、変更は一括で最大 100 件、一覧は値ごとに ResourceRecord を返す。TestDNSAnswer は保存済みレコードだけを参照する。プライベートゾーン、外部 DNS、実際の委任、署名付き SDK セッション、CloudFormation 連携は未対応。

Rust の AWS カタログは Kinesis Video Streams の設定14操作に対応する。CreateStream、DescribeStream、ListStreams、UpdateStream、UpdateDataRetention、DeleteStream は SQLite 上のメタデータを扱う。同名再作成時の ARN 再利用を防ぐため、作成時刻のミリ秒値をストリームと同じトランザクションで保存する。更新時は現在のバージョンを照合し、保持期間は 0〜87,600 時間の設定値として扱う。CreateSignalingChannel、DescribeSignalingChannel、ListSignalingChannels、UpdateSignalingChannel、DeleteSignalingChannel は SINGLE_MASTER の設定を扱う。各種類はリージョンごとに最大50件で、TagResource、UntagResource、ListTagsForResource を共用する。GetDataEndpoint、メディアの送受信、断片の保存、シグナリング接続は未対応。

AWS を有効にしたネイティブ Rust 版の DynamoDB は AWS JSON 1.0 の `POST /` と `X-Amz-Target: DynamoDB_20120810.<操作名>` を使います。認証後の機能一覧の `services.dynamodb` に次の 7 操作を掲載します。`CreateTable`, `ListTables`, `DescribeTable`, `DeleteTable`, `PutItem`, `GetItem`, `DeleteItem`。各テーブルはパーティションキーと任意のソートキーを持ち、セカンダリインデックスには対応しません。条件式はパーティションキーに対する `attribute_exists` と `attribute_not_exists` に限ります。ローカル上限は 100 テーブル、1 テーブル 10,000 項目、1 項目 400 KiB です。

Rust の AWS カタログは Deadline Cloud のレンダリング設定を SQLite に保存する。ファーム、キュー、フリート、ストレージプロファイル、上限、予算の作成・取得・一覧・更新・削除と、ファーム、キュー、フリートの TagResource、UntagResource、ListTagsForResource の計33操作を扱う。キューとフリートでロールを指定する場合は既存の iam:PassRole 判定を使う。フリートの更新時は保存済みの値と合わせてワーカー数の範囲を検査する。予算や上限による実行制御は行わない。

Rust 版はこのほか、`CreateJob`、`GetJob`、`ListJobs`、`UpdateJob` とステップ・タスクの取得、一覧、更新の計10操作を扱う。ジョブ単位の既存の認可判定を使い、ジョブ、ステップ、タスクのメタデータを SQLite の `aws_deadline_metadata` にジョブごとに保存する。旧形式の独立した1ステップ・1タスクの記録も読み取れる。保持期間は120日で、キュー削除時には連動して削除する。

- テンプレートは最大64 KiB の JSON 形式の `jobtemplate-2023-09` に限る。ジョブパラメーターは最大50個の `STRING` に対応する。指定値または既定値は Unicode スカラー値で1〜1,024文字とし、NUL と波括弧を含めない。ジョブ名の `{{Param.Shot}}` はパラメーター `Shot` の値に置換し、置換後の名前にも下記の制限を適用する。
- ステップ数は1〜200。依存先は先に宣言したステップに限る。各ステップは既定で1タスクを持つ。タスクパラメーターには、非負整数の両端を含む昇順の `INT` 範囲を1つ指定できる。`1-3` なら3タスクを生成する。1ジョブの上限は合計10,000タスク。
- 優先度とタスクの状態を更新できる。独立タスクの初期状態は `READY` で、`UpdateTask` で明示した `PENDING` は保持する。依存タスクは `PENDING` で始まり、依存先がすべて成功すると `READY` になる。一時停止、取消、再投入、失敗・成功の指定に対応する。ジョブが `FAILED`、`CANCELED`、`SUCCEEDED`、`SUSPENDED`、`NOT_COMPATIBLE` のいずれかならアーカイブできる。未完了の `READY` ジョブのアーカイブやアーカイブ後の更新は `ConflictException`（HTTP 409、`STATUS_CONFLICT`）で拒否する。
- ジョブ・ステップ・タスクの一覧は1ページのみ。件数が `maxResults` または100件を超える要求には対応しない。Go 版で使える YAML、後から宣言するステップへの依存、ページ分割は Rust 版では使えない。ほかのテンプレート版、添付、既存ジョブの複製も対象外。Rust 版は必須の `onRun.command` が空白だけでないことを検査し、コマンドを保存も実行もしない。両版ともワーカーの確保やレンダリングは行わない。

Deadline の静的なジョブ名は1〜128文字、ステップ名は1〜64文字で、Unicode スカラー値を数える。ASCII の英数字・空白・ピリオド・アンダースコア・ハイフン、漢字・ひらがな・カタカナの文字、長音符「ー」と記号 `・、。（）「」『』【】［］` を許可する。例としてジョブ「月次・集計」のステップ「集計（東京）」を保存できる。制御文字やその他の記号には対応しない。

Rust 版の AppStream は `CreateStack`、`DescribeStacks`、`UpdateStack` でローカルのスタック情報を保存・参照・更新する。作成時と `TagResource` では入れ子の文字列とタグキーを保存前に検査する。`DeleteStack` は未割当のスタック、`DeleteFleet` は保存済みの停止中かつ容量ゼロの Elastic フリートを削除する。削除と同じトランザクションで両者の関連付けを確認し、関連付けがあれば `ResourceInUseException` を返す。ユーザー割当のあるスタックや条件外のフリートの削除は HTTP 501 のままとする。保存済みの停止中かつ容量ゼロの Elastic フリートでは `UpdateFleet` で `DisplayName` と `Description` を更新できる。他の更新項目が混在する場合は何も保存せず HTTP 501 を返す。`CreateFleet` は未対応。ストリーミングは開始しない。

Rust 版の Rekognition は `CreateProject` でプロジェクト情報を保存する。Go 版と同じく `AutoUpdate` を指定する場合は、無効化する場合も `Feature=CONTENT_MODERATION` が必要になる。作成時に学習や画像処理は行わない。

Rust 版の WorkSpaces Secure Browser（`workspaces-web`）はローカルのポータル情報の作成・取得・一覧・更新に対応する。取得・更新には完全なポータル ARN が必要。ブラウザーセッションは開始しない。認証設定、カスタマー管理キーによる暗号化、ポータル削除は対象外。

Rust 版の AWS Telco Network Builder（`tnb`）は空の関数パッケージとネットワークパッケージの作成・取得・一覧に対応する。作成時にはメタデータを保存し、オンボーディング状態は `CREATED` になる。内容のアップロードやネットワークインスタンスの起動は行わない。

Rust 版の CodeCommit は、リポジトリの作成・取得・一覧・削除、説明の変更、タグの追加・一覧・削除を扱う。`CreateRepository` は名前の末尾が小文字の `.git` なら `InvalidRepositoryNameException` で拒否する。Go 版のファイル、コミット、ブランチ操作はこの Rust 版の対応範囲に含まれない。

AWS を有効にしたネイティブ Rust 版の SimpleDB は `us-east-1` で Query/XML 2009-04-15 を使います。認証後の機能一覧の `services.simpledb` にドメインの作成、一覧、削除、メタデータ取得、属性の取得、書き込み、削除と Select の 8 操作を掲載します。

AWS を有効にしたネイティブ Rust 版の Elastic Load Balancing v2（ELBv2）は、Query/XML の 8 操作に対応します。`X-Simulator-Service: elasticloadbalancing` を指定し、`Version=2015-12-01` と `Action` をフォーム形式で `POST /` に送ります。

- ターゲットグループの操作は `CreateTargetGroup`、`DescribeTargetGroups`、`ModifyTargetGroup`、`DeleteTargetGroup` です。新規作成は `TargetType=lambda` に限ります。
- タグの操作は `AddTags`、`RemoveTags`、`DescribeTags` です。
- `DescribeLoadBalancers` で保存済みのロードバランサーを一覧できます。

設定はリージョンごとに SQLite に保存します。CLI は `/_elb/{region}/{名前}/{ポート}/{パス}` への要求を、登録した Lambda 関数か、同じスタックの仮想マシンへ渡し、定期的なヘルスチェックも行います。署名付き SDK セッションには対応していません。

Rust の AWS カタログは MediaPackage VOD のグループと暗号化を伴わないパッケージ設定を SQLite に保存する。各リソースの作成、取得、一覧、削除と共通の TagResource、UntagResource、ListTagsForResource の計11操作を扱う。リージョンごとに最大10グループ、各グループに最大10設定を保存できる。グループの削除前に配下の設定を削除する。Authorization 指定、UpdatePackagingGroup、アセット、ログ設定、メディア処理、配信には対応しない。

ネイティブ Rust 版の Amazon Forecast はデータセットの定義とグループ構成を SQLite に保存する。各リソースの作成・取得・一覧・削除と UpdateDatasetGroup の計9操作を扱う。構成の置換時はグループと指定した全データセットの権限を確認する。同じリージョン・ドメインで種類ごとに1件、合計3件まで登録できる。作成時のタグ指定に加え、データセットとグループのタグを追加・削除できる。

既存のデータセットインポートジョブ、予測器、予測は保存済みメタデータの取得と一覧に対応する。一覧はリージョン単位で、フィルターとページ送りを使える。タグ一覧はこれら3種類とデータセット、グループで利用できる。以上の計18操作を扱う。ジョブ・予測器・予測の作成と削除、実データのインポート、暗号化、学習、推論は未対応。

ネイティブ Rust 版の Amazon Fraud Detector はエンティティ種別、ラベル、結果、EVENT 変数、リストのメタデータをリージョン別に保存する。最初の3種類は同名の再登録時に未指定の説明を保持し、タグを統合する。変数とリストの設定は作成・更新・一覧・削除できる。タグの追加・削除・一覧に対応する。イベント種別は取り込み無効かつ EventBridge 転送なしの定義だけを保存・一覧・削除できる。更新時は既存の変数とラベルへの参照を保持する。ディテクターは既存レコードの一覧に限る。リスト要素、イベント取り込み、ディテクター設定、ルール、モデル操作、予測には対応しない。

ブラウザーの `tenka-sim-browser` を `aws-ssm` だけでビルドすると、認証後の `GET /_simulator/v1/capabilities` に SSM だけが現れる。状態はメモリー上に置き、パラメーターは String と StringList を扱う。大きな文書には `tenka_reserve` でヘッダー込み最大 17 MiB の要求領域を確保し、`tenka_send` を一度呼ぶ。メモリー拡張後はビューを取り直し、次の要求の前に `tenka_reply` の応答をコピーする。

ブラウザーの構成は `tenka-sim-browser` の Cargo metadata にある `tenka.browser` から選ぶ。ローカルの feature 依存をたどり、各構成のサービスと必要なサービスの和集合を認証後の機能一覧と照合する。Python の遅延読み込みは `lazyPython` のある構成だけで行う。

ブラウザー版の `aws-lambda` は、Simulator と同じ専用 Worker で初回呼び出し時に Python を読み込む。実行中に SQLite の借用を保持せず、SSM の呼び出しごとに実行ロールの現在の権限を確認する。同期実行中は Worker が新しいメッセージを処理できないため、処理系内で期限を確認する。JSPI や共有メモリーは不要。

ブラウザー版の `aws-cloudformation` は `aws-lambda` に CloudFormation と API Gateway を追加する。配備前に全リソースの型を検査し、対象外の型を含む場合はその型を返す。スタックとステージは同一 Worker の SQLite で管理する。ステージの呼び出しは保存済みのデプロイ、関数の許可と実行ロールを照合し、関数の制限時間と REST の 29 秒の短い方を適用する。ページの表示は呼び出し側が担当する。

Python を有効にしたネイティブの Rust 版では、256 KiB までの ZIP から Lambda 関数を作成し、同期呼び出しやバッファ形式の関数 URL で実行できます。対応する S3 と SSM の操作には、関数のリージョンで保存済みの実行ロールを使います。CloudFormation でも `AWS::Lambda::Function` を作成できます。

Python を有効にしたネイティブの Rust 版では API Gateway の REST API も利用できます。ステージにデプロイすると Lambda プロキシを呼び出せます。ルートの変更は再デプロイ後に反映されます。

Rust 版の CloudFormation Query API では、`ValidateTemplate`、`CreateStack`、`DescribeStacks`、`DescribeStackEvents`、`GetTemplate`、`DeleteStack` を使えます。JSON または YAML を `TemplateBody` で直接送ってください。この版では `TemplateURL` を解決できません。スタックで作成できるリソースは `AWS::S3::Bucket`、`AWS::SSM::Parameter`、`AWS::IAM::Role`、`AWS::IAM::InstanceProfile`、`AWS::IAM::ManagedPolicy`、`AWS::Logs::LogGroup` です。`--battle-runtime-config` を指定すると、`AWS::EC2::Instance` 1 台とそのネットワークも作成できます。インスタンスは仮想マシンとして起動してユーザーデータを実行し、Run Command、コンソールのターミナル、イベントの capability API から使えます。開いている Web ポートは `/_ec2/{region}/{instance-id}/{port}/{path}` で応答し、同じスタックの Application Load Balancer からもつながります。同じスタックの `AWS::RDS::DBInstance` の PostgreSQL は、その仮想マシンの中で動きます。CloudShell と、AWS CLI の `aws ssm start-session` でシェルを開けます。ロールは、このインスタンスの[カスタムインベントリ](../ssm-custom-inventory.md)を保存できます。CloudShell はスタックにも VPC にも属さない別の仮想マシンで動き、参加者のロールの認証情報を使います。認証情報はサインイン、仮想マシン、ロールセッションのどれかが終わると無効になります。IAM リソースには `CAPABILITY_IAM` または `CAPABILITY_NAMED_IAM` が必要です。IAM の名前を指定する場合は `CAPABILITY_NAMED_IAM` を使ってください。参加者トークンだけでは、スタックの詳細、イベント、テンプレートを取得できません。署名を検証した SDK 要求にも各操作の権限が必要です。 Query の本文上限は 1 MiB です。予約済みのローカル SDK 認証情報を使った署名付き要求には、先に認証処理の 256 KiB 制限が適用されます。 ネイティブ CLI は `AWS::CloudFormation::CustomResource` と `Custom::*` の作成・削除時にローカルの Lambda 関数を呼び出し、再起動時に未完了のスタックの処理を再開します。

Python を有効にしたネイティブの Rust 版は、スタックの作成と削除で次の CloudFormation リソースにも対応します。`UpdateStack` は未対応です。

- `AWS::ApiGateway::RestApi` は `EndpointConfiguration.Types` に `["REGIONAL"]` を明示します。経路には `AWS::ApiGateway::Resource` と `AWS::ApiGateway::Method` を使います。メソッドは `AuthorizationType: NONE`、API キー不要、Lambda の `AWS_PROXY` 統合に限り、`IntegrationHttpMethod` は `POST` です。メソッドを作成してから `AWS::ApiGateway::Deployment` を作成し、`AWS::ApiGateway::Stage` でその配備を指定します。
- `AWS::Lambda::Function` には Python 3.12 のソースを直接記述します。API Gateway からの呼び出しには `AWS::Lambda::Permission` でローカルの `SourceArn` を限定して `lambda:InvokeFunction` を許可します。`AWS::Lambda::Url` は修飾子のないローカル関数を対象とし、`AuthType: NONE` とバッファリングした応答だけに対応します。公開するには URL の呼び出し許可と、URL 経由に限定した関数の呼び出し許可が両方必要です。

ネイティブ Rust 版の SNS は Query/XML 2010-03-31 の `POST /` を 1 MiB まで受け付けます。`X-Simulator-Service: sns` またはローカル SDK の署名スコープで SNS を指定します。認証後の機能一覧の `services.sns` にトピック、購読、発行の 11 操作を掲載します。ローカルの Standard SQS キューには、呼び出し元が全宛先の `sqs:SendMessage` 権限を持つときに同一トランザクションで配信します。HTTP と HTTPS の購読は記録のみで、外部へ送信しません。FIFO 発行には対応しません。

AWS を有効にしたネイティブ Rust 版の SQS は Standard キューに対応します。AWS JSON 1.0 の `POST /` で `X-Amz-Target: AmazonSQS.<操作名>` を指定します。認証後の `GET /_simulator/v1/capabilities` の `services.sqs` に次の 10 操作を掲載します。`CreateQueue`, `ListQueues`, `GetQueueUrl`, `DeleteQueue`, `SendMessage`, `ReceiveMessage`, `DeleteMessage`, `DeleteMessageBatch`, `ChangeMessageVisibility`, `GetQueueAttributes`。ローカル上限はキュー 1,000 個、リクエスト 320 KiB、メッセージ 256 KiB、一括削除 10 件です。FIFO キューと Query プロトコルには対応しません。

Rust 版の CloudWatch Logs では、AWS JSON 1.1 で `X-Amz-Target` の先頭に `Logs_20140328.` を指定します。ロググループとストリームの作成・一覧取得・削除、ログイベントの書き込みと取得、ロググループの保持期間の設定と解除ができます。

[ローカル CUR](../cost-usage-reports.md) は、S3 の現行オブジェクトサイズを集計し、定義と配信世代、圧縮 CSV、manifest を同じ SQLite トランザクションで確定する。ネイティブ IAM の呼び出し時点の権限で入力と出力を照合する。

[Cost Explorer](../cost-explorer.md) は演習用単価を指定した場合に、同じトランザクションで S3 の現行バイト数とタグを測定する。保存済みのタグが S3 の検証に失敗した場合はレポートと測定値の更新を取り消し、直前の世代を保持する。各日の最後の実測値が日別費用を決め、直近の異なる2秒の実測値から日別予測の平均を求める。

[Timestream for LiveAnalytics](../timestream-records.md) は、同じ署名名とターゲット接頭辞を使う ingest/query の操作を公式モデル単位で解決する。ローカルテーブルの作成世代に測定値とページを束縛し、現在の権限・保持期間・Versionを検証して SQLite に確定する。表を削除すると同一トランザクションでその測定値と問い合わせ結果も削除する。

Amazon SageMaker のプロジェクトとドメインは、リージョンごとのメタデータとして共有カタログの SQLite に保存する。Service Catalog 製品や Studio アプリケーション、EFS、計算資源は作成せず、それらを必要とする入力は ValidationException で拒否し、実装していない操作は HTTP 501 を返す。[仕様と未確認事項](../aws-sagemaker.md)

Amazon SageMaker AI のトレーニングジョブとエンドポイントは、組み込みアルゴリズム Linear Learner の公式イメージ URI だけを受け付ける。コンテナーは動かさず、`internal/aws/catalog/sagemaker_linear.go` の独自のトレーナーが計算するため、数値は AWS のアルゴリズムと一致しない。作成要求は、リソースと作業の行（`aws_sagemaker_work`）を同じトランザクションで保存する。ワーカーは、実行ロールの権限でローカル S3 を読み、トランザクションの外で計算し、成果物と結果の状態を一緒に保存する。再起動で中断した作業は最初からやり直す。結果を保存できない作業は Failed で終え、同じ計算を繰り返さない。エンドポイントは、全バリアントの成果物を読み込めたときだけ InService になり、更新に失敗すると Failed になるが以前のバリアントで応答を続ける。InvokeEndpoint には、読み込んだモデル（`aws_sagemaker_loaded`）で答える。[対応範囲と上限](../aws-sagemaker.md#training-and-inference)

EC2 Image Builder は、コンポーネント、イメージレシピ、インフラストラクチャ設定、イメージパイプライン、イメージをチームごとの SQLite に保存し、イメージのビルド状態を時計から読み取り時に計算する。インスタンスの起動、コンポーネントの実行、配布、AMI の作成は行わず、`AVAILABLE` のイメージも `outputResources` を持たない。インフラストラクチャ設定とイメージパイプラインはネイティブ API で更新でき、手動開始はパイプラインの有効・無効に依存しない。ワークフロー、コンテナレシピ、インポートは HTTP 501 で拒否する。[操作と制限](../aws-imagebuilder.md)

Amazon Managed Service for Prometheus は、ワークスペース、ルールグループ名前空間、アラートマネージャー定義を botocore の amp モデルで扱い、公式パスの remote write、インスタントクエリ、範囲クエリ、ルールとアラートの読み取りをシミュレーターが直接処理する。サンプルはワークスペースに従属する SQLite の表に保存し、ワークスペースの削除と同じトランザクションで消える。拒否された書き込みは何も保存しない。クエリは PromQL の限定サブセットだけを評価し、それ以外は 400 で拒否する。記録ルールとアラートルールはバックグラウンド処理を持たない。ワークスペースを読むリクエストが、前回からエンジンの時計までに来た評価時刻をグループごとに一度だけ順に評価し、記録した系列とルールの状態を保存する。記録した系列は書き込まれたサンプルと別の表と上限を持ち、古いものから消える。通知と外部 Prometheus は対象外。[操作と制限](../aws-managed-prometheus.md)

AWS User Notifications は、通知設定・イベントルール・チャネルの関連付けをチームごとの SQLite に保存する。シミュレーター内で実際に起きた CodeCommit のブランチ変更を、記録と同じトランザクションで有効なイベントルールに照合し、変更のあったリージョンにだけ通知を保存する。集約は行わないため aggregationDuration は NONE だけを受け付け、通知ハブやチャネルへの配信は行わない。[保存と認可の仕様](../aws-user-notifications.md)

AWS Elastic Beanstalk は、アプリケーションとバージョンに加えて環境を、チームごとの SQLite にリージョン別に保存する。シミュレーターはインスタンスを実行しないため、環境の起動と更新は常に失敗として記録する。状態は保存した直近の操作とエンジンの時計から読み取り時に求め、バックグラウンド処理を持たない。プラットフォーム、DNS 名、ValidateConfigurationSettings は 501 または検証エラーで拒否する。[環境のライフサイクル](../aws-elasticbeanstalk.md)

AWS Elastic Beanstalk の構成は、プラットフォームカタログを持たないため、開発者ガイドの「General options for all environments」に記載された一般オプション（Auto Scaling の MinSize と MaxSize、デプロイポリシー、タイムアウト、ヘルスチェック無視、環境タイプ）と環境プロパティだけを扱い、それ以外の名前空間やオプションは InvalidParameterValue で拒否する。構成テンプレートはアプリケーションの子としてリージョンごとに最大 2000 件保存し、ソリューションスタック、プラットフォーム、別のテンプレート、稼働中の環境のいずれか一つから作成する。環境は作成時にテンプレートの設定のコピーを保存し、テンプレートの変更や削除の影響を受けない。設定はどこにも適用されず、UpdateEnvironment による構成変更はバージョンのデプロイと同じく失敗として記録されるため、環境の保存済み構成は作成後に変わらない。[構成](../aws-elasticbeanstalk.md#configuration)

Amazon EC2 Auto Scaling は、起動設定に加えて Auto Scaling グループと単純・ステップのスケーリングポリシーを、チームごとの SQLite にリージョン別に保存する。シミュレーターはインスタンスを起動しないため、グループの Instances は常に空であり、容量の遷移は MinSize と MaxSize の範囲内での DesiredCapacity の変更だけである。変更後のクールダウンは終了時刻を保存し、要求のたびにエンジンの時計と比較する。バックグラウンド処理は持たない。起動テンプレート、ターゲット追跡・予測スケーリング、ライフサイクルフック、ロードバランサー、タグの変更は検証エラーまたは 501 で拒否する。[グループ、ポリシー、クールダウン](../aws-ec2-auto-scaling.md)

AWS Audit Manager は、カスタムコントロール、カスタムフレームワーク、評価をカタログ行として、エビデンスフォルダー、エビデンス、レポート記録を専用テーブルとして、リージョンごとにチームの SQLite へ保存する。エビデンスは、呼び出し元が取り込んだテキストとローカル S3 オブジェクトの URI、および CloudTrail イベント履歴からコントロールのキーワードに一致した書き込みイベントである。収集は Audit Manager の各操作の直前に、前回の続きから行う。バックグラウンド処理は持たない。Config、Security Hub、API 呼び出しからは収集しない。評価レポートは選択済みエビデンスを JSON 文書にまとめ、レポート記録と同じトランザクションで評価の S3 送信先へ書き込む。書き込めない場合はバケットを変更せず FAILED の記録を残す。署名付き URL と AWS 署名の検証は提供しない。[操作、認可、制限の仕様](../aws-audit-manager.md)

Amazon Fraud Detector は、変数、イベントタイプ、ディテクター、ルールバージョン、ディテクターバージョン、モデルのメタデータを共有カタログ表の行として保存し、GetEventPrediction で 1 つのディテクターバージョンのルール式をローカルで評価する。モデルは学習せず、イベントも保存しないため、モデルバージョン、外部モデル、イベント保存、バッチジョブは未対応として HTTP 501 を返す。ACTIVE にできるバージョンは 1 つで、参照中の変数、ラベル、結果、ルールバージョンの削除は ConflictException で拒否する。[操作と制限](../aws-fraud-detector.md)

AWS CloudTrail は、カタログエンジンが実行した各リクエストを管理イベントとしてチームごとの SQLite に 1 件ずつ保存し、LookupEvents がリージョン単位で過去 90 日分を返す。リクエストとレスポンスの本文は保存しない。証跡は設定とログ記録状態だけを保存し、ログファイルは配信しない。カタログエンジン外のサービスでは、AWS Lambda の UpdateFunctionCode、IAM の UpdateAccessKey、S3 バケットのパブリックアクセスブロックの変更、Systems Manager の PutParameter だけを、実際のハンドラーの成功と拒否から記録し、値は決めた一覧だけを残す。それ以外のリクエストと S3 のオブジェクト操作は記録しない。調査の演習が始まる前の出来事は、チームの運営者だけが、合成と明示したイベントとして追加できる。イベントを編集または削除する操作はない。追加できる件数の上限は記録したイベントの上限と別なので、互いを押し出さない。GuardDuty、Detective、Audit Manager、Security Lake は、追加されたイベントを読まない。認証を有効にした場合も、運営者または引き受けたロールのローカル SigV4 で LookupEvents だけを受け付けるため、公式の AWS CLI で同じ履歴を読める。ロールのセッションは、署名の検証時に読んだポリシーで判定する。[イベント履歴と制限](../aws-cloudtrail.md)

IAM ロールのアクセス許可の境界は、管理ポリシーへの参照としてチームごとの SQLite に保存する。境界の既定版の文は、ロールのポリシーをまとめた保存済み文書に別の項目として書き、評価はその文書だけを読む。境界、既定版、ロールのポリシーのどれを変えても、同じ transaction で文書を更新する。利用者の文書にこの項目があれば拒否する。条件付きの文は一つずつ評価し、シミュレーターが値を知らない条件キーで決まる許可は与えず、拒否は明示の拒否として扱う。詳しくは [IAM](../iam.md) と[条件](../iam-policy-conditions.md)。

AWS IAM Identity Center は、インスタンス、許可セット、アカウント割り当て、その作成・削除リクエストをチームごとの SQLite に保存する。割り当て先はシミュレーターのアカウントだけで、リクエストはエンジン時刻で固定 2 秒間 IN_PROGRESS となり、読み取り時に SUCCEEDED と判定する。ID ストア、IAM ロール、ポータル、SSO トークンは作らないため、割り当ては記録にとどまる。[操作と制限](../aws-iam-identity-center.md)

AWS AppConfig は、ホスト型の設定バージョンと展開をチームごとの SQLite に保存する。展開の状態、進捗率、イベントログは保存せず、開始時刻と開始時にコピーした戦略をエンジンの時計で評価して読み出しごとに導出する。バックグラウンド処理はなく、再起動しても結果は変わらない。環境ごとに進行中の展開は 1 件で、環境の State は最新の展開から導く。検証は draft-4 の部分集合のみで、LAMBDA 検証、外部の LocationUri、EXPONENTIAL 戦略、拡張機能、データプレーン（GetLatestConfiguration）は実装せず明示的に拒否する。[仕様と制限](../aws-appconfig.md)

Rust 版 CLI の AWS カタログは、展開戦略の定義を作成・取得・一覧表示・更新できます。作成には `ReplicateTo=NONE` を指定します。SSM ドキュメントへの複製は拒否します。戦略の削除と設定の展開は未対応です。

AWS Account Management は、チームごとの SQLite に単一のアカウント名と主要連絡先を保存する。代替連絡先は既存の種類別レコードを引き継ぎ、組織メンバーのアカウントを扱わない。[保存と認可の仕様](../aws-account-management.md)

Amazon WorkSpaces Thin Client は、チームごとの SQLite に環境を保存し、作成時にローカルのアクティベーションコードを発行する。旧版が東京リージョンに保存した環境は一覧・参照・削除できる。Thin Client の実機は持たない。運営者だけが呼べる制御 POST /_simulator/v1/thinclient/devices で、アクティベーションコードを使って合成デバイスを登録する。登録解除したデバイスは DEREGISTERING のまま残り、運営者が POST /_simulator/v1/thinclient/resets で初期化の完了を伝えると DEREGISTERED または ARCHIVED になる。デバイスが残っている環境は削除できない。ソフトウェアセットの操作は HTTP 501 で拒否する。[環境とデバイスの仕様](../aws-workspaces-thin-client.md)

AWS Clean Rooms は、コラボレーション、作成者のメンバーシップ、集計分析ルール付きの設定済みテーブルと関連付けを `aws_catalog_resources` と専用テーブルに保存する。保護クエリはリクエスト内で、関連付けのロールが読めるローカル S3 上の Glue テキストテーブルに対して限定 SQL を実行し、ルールの最小値を満たさないグループを除いた CSV を結果ロールまたは呼び出し元の権限でローカル S3 に書く。単一アカウントのため招待メンバーは参加せず、結合、分析テンプレート、ML は 501 または拒否とする。[範囲と制限](../aws-clean-rooms.md)

AWS IoT Core は、証明書を専用の SQLite テーブルに Region ごとに保存し、ポリシーとモノへのアタッチを ARN で参照する。CreateKeysAndCertificate の秘密鍵は応答で一度だけ返し、保存しない。メッセージは iot-data の Publish と、既存の HTTP ポートの `/mqtt`（WebSocket 上の MQTT 3.1.1、QoS 0 と 1）で送受信する。`/mqtt` は、シミュレーターの STS セッションまたは運用者のキーによる署名付き URL を検証し、`iot:Connect`、`iot:Publish`、`iot:RetainPublish`、`iot:Subscribe`、`iot:Receive` を IAM ポリシーで評価する。資格情報は、パケットの受信と配信のたびに確認し直す。保持メッセージだけを SQLite に保存し、接続、サブスクリプション、未配信のメッセージはメモリに置いてプロセスとともに終える。パブリッシュは購読者ごとの上限付きキューに積むだけなので、遅い購読者はほかの接続を待たせない。WebSocket のハンドシェイクとフレームは `internal/websocket` にまとめ、ターミナルと共用する。X.509 クライアント証明書による接続、MQTT 5、永続セッション、デバイスシャドウは提供しない。[証明書、メッセージの仕様](../aws-iot-core.md)

AWS IoT のルールは、SQL とアクションを保存の前に検証し、公式の SQL の部分集合だけを受け付ける。受け付けたメッセージは、発行と同じトランザクションでルールごとの待ち行列（SQLite、件数と量に上限あり）に入れ、ワーカーが 1 秒ごとに古い順で実行する。1 件のメッセージについて、アクションの書き込み、結果の記録、待ち行列からの削除は 1 つのトランザクションなので、途中で止まれば全部を戻し、次の起動でやり直す。3 回の起動で終わらないメッセージは、捨てて記録に残す。2 回動く可能性があるのは Lambda の関数だけである。権限は、保存するときに `iam:PassRole`、実行するたびにアクションの roleArn のポリシーで評価する。Lambda のアクションは、関数のリソースポリシー（`iot.amazonaws.com`、SourceArn はルールの ARN だけ）で評価する。失敗したアクションは再試行せず、errorAction に渡す。結果は運用者だけが読める記録に残す。本文は入れないが、テンプレートで置き換えた値が宛先と理由に入ることがあるので、それぞれ 512 バイトで切る。republish の連続は 10 回で止める。新しい待ち受けポートは開かない。[ルールの仕様](../aws-iot-core.md#rules)

AWS IoT Device Defender は、保存済みの証明書とポリシーを公式の 17 の検査のうち 3 つで監査し、監査とその検出結果を 1 つのトランザクションで保存する。残りの検査は理由を付けて拒否する。セキュリティプロファイルの違反は、運営者だけが使える `POST /_simulator/v1/iot/device-metrics` で報告した合成の値から計算し、通信は観測しない。[監査と違反の仕様](../aws-iot-device-defender.md)

AWS Resource Access Manager は、シミュレーターのアカウントが所有するリソース共有に、12 桁のアカウント ID のプリンシパルを関連付ける。新しいプリンシパルごとに保留中の招待を 1 件作り、承諾と拒否はそのアカウント宛ての招待にだけ働く。共有に入れられるリソースは、同じリージョンに実在する Transit Gateway と VPC Lattice のサービス、サービスネットワークで、種類と、リソースを加える呼び出し元に AWS が求めるそのサービスの IAM アクションは、各サービスの仕様が `Shareable` で宣言する。関連付けは記録であり、他のアカウントがリソースを使うことはできないため、`ListResources` は `UNAVAILABLE` と理由を返す。権限と組織のプリンシパルは拒否する。共有の削除はプリンシパル、リソースの関連付け、招待を、リソースの削除はその関連付けを、同じトランザクションで消す。[仕様と制限](../aws-resource-access-manager.md)

AWS CodeDeploy は、Server プラットフォームのデプロイグループとデプロイをチームごとの SQLite に保存する。インスタンスへの配布は行わないため、デプロイはエンジン時計で作成 10 秒後に `NO_INSTANCES` で失敗し、成功しない。停止とロールバック要求は記録だけを残し、ロールバック用のデプロイは作らない。Lambda と ECS のデプロイグループ、通知、アラーム、Auto Scaling 連携は拒否する。[操作と制限](../aws-codedeploy.md)

AWS Glue のジョブ実行は、`JobMode` が `VISUAL` で S3 の CSV 読み取り、ApplyMapping、S3 の CSV 書き込みの三つのノードだけを持つジョブに限る。`StartJobRun` はリクエスト内で完了し、ジョブのロールで S3 を読み書きし、実行履歴をチームごとの SQLite に保存する。スクリプトジョブ、クローラー、トリガーは実行せず 501 を返す。[仕様と制限](../aws-glue.md)

Amazon Comprehend のカスタム分類は、`CreateDocumentClassifier` がリクエスト内でローカル S3 の COMPREHEND_CSV（ラベル、文書の 2 列）からマルチクラス分類子を学習し、`StartDocumentClassificationJob` がリクエスト内で入力を分類して `output.tar.gz` をローカル S3 に書く。S3 へはデータアクセスロールの権限だけで読み書きする。モデルはシミュレーター独自の多項ナイーブベイズで、学習データから計算するが Amazon Comprehend のモデルではなく、スコアも比較できない。分類子、モデル、ジョブはチームごとの SQLite にリージョン単位で保存する。検出 API、エンドポイント、マルチラベル、その他の分析ジョブは 501 または InvalidRequestException で拒否する。[仕様と制限](../aws-comprehend.md)

Amazon Braket の量子タスクは、SV1 の ARN で提供するシミュレーター独自の状態ベクトル計算で実行する（最大 12 量子ビット、明示したゲートだけの OpenQASM 3 の部分集合）。`CreateQuantumTask` はプログラムを検証し、トランザクションの外で状態ベクトルを計算して、タスクの ARN から作ったシードでショットを標本化し、`results.json` をローカル S3 に書いてタスクと同じトランザクションで保存する。状態ベクトルは Amazon Braket default simulator の結果と照合したテストデータで検証する。AWS の SV1 や QPU ではなく、ハイブリッドジョブは 501 を返す。[仕様と制限](../aws-braket.md)

Amazon EMR は、クラスターと S3DistCp ステップをチームごとの SQLite に保存する。ステップは、クラスターの EC2 インスタンスプロファイルのロールの権限だけで、同一リージョンの S3 プレフィックス間のオブジェクトを複製する（Hadoop、インスタンス、JVM は存在せず、それ以外のジャーとリモート実行は拒否する）。バックグラウンド処理はなく、期限を迎えたステップは、そのクラスターを最初に読むリクエストがエンジン時計で実行する。1 ステップは全ファイルを書くか何も書かない。[操作と制限](../aws-emr.md)

AWS License Manager は、ライセンス設定と EC2 インスタンス・AMI との関連付けをチームごとの SQLite に保存する。関連付けは利用者が名指しした ARN の記録であり、リソースの存在を確認せず、関連付けたインスタンスを 1 台の実行中インスタンスとして数える。ハード上限は書き込みトランザクション内で数えて関連付けを拒否するが、インスタンスの起動は拒否しない。関連付けはシミュレーターの EC2 インスタンスや CloudFormation とは連動しない。消費数は読み取り時に関連付けから導出する。[関連付けと上限の仕様](../aws-license-manager.md)

AWS App Runner のサービスは、チームごとの SQLite に設定と操作履歴を保存する。公式イメージ python:3.12 と `python3 -c` の StartCommand だけを、同梱の Python サンドボックスで実行する。サンドボックスにソケットはなく、アダプターが標準ライブラリの HTTP サーバーへリクエストを一件ずつ渡す。プロセスは常駐せず、リクエストとヘルスチェックごとにプログラムを最初から実行する。デプロイは操作と同じトランザクションで記録し、ワーカーがトランザクションの外でヘルスチェックを実行して結果を記録する。失敗したデプロイは最後の正常なバージョンを残し、正常なバージョンが一度もないサービスは CREATE_FAILED になる。ほかのイメージ、シークレット、インスタンスロールはデプロイを失敗させる。ソースコードリポジトリは拒否する。[状態モデルと制限](../aws-apprunner.md)

AWS End User Messaging Push（Amazon Pinpoint の API）は、プロジェクトと GCM（FCM）・APNs チャネルをチームごとの SQLite にリージョン別に保存する。チャネルの認証情報は項目がそろっているかだけを確認して保存せず、Apple や Google には接続しない。SendMessages は端末アドレスごとに、チャネルが有効ならローカル受信先への配信（SUCCESSFUL）、そうでなければ PERMANENT_FAILURE を記録し、記録はチームのオペレーターだけが読める。AWS が 2026 年 10 月 30 日の Amazon Pinpoint 終了で提供をやめたエンドポイントとエンドポイント ID 宛ての送信は拒否する。[操作と制限](../aws-end-user-messaging-push.md)

Amazon ECS のタスクとサービスは、既存のクラスターとタスク定義と同じ `aws_catalog_resources` の行としてチームごとの SQLite に保存する。公式の `python:3.12` イメージと `python3 -c` のコマンドを持つコンテナが一つだけの Fargate タスクは、バックグラウンドのワーカーが古い順に一つずつ、AWS Batch のジョブと同じ CPython/WASI で実行する。受け付けたトランザクションでタスクを保存するため、再起動後も待機中のタスクは実行される。状態、終了コード、停止コード EssentialContainerExited は実行の結果であり、`awslogs` の出力は実行ロールの権限で CloudWatch Logs のストアに書く。コンテナランタイムは持たないため、それ以外のタスクは 2 秒間 PROVISIONING の後、停止コード TaskFailedToStart と理由を付けて STOPPED になる。StopTask は待機中のタスクも実行中のタスクも UserInitiated で停止し、タグを削除する。実行は最長 30 秒で、動き続けるサービスのタスクは実行できないため、サービスは desiredCount 0 のみを受け付け、EC2・外部インスタンス・ロードバランサー・ECS Exec などは拒否する。[タスク・サービスと制限](../aws-ecs.md)

Amazon WorkSpaces Applications は、Elastic フリート、スタック、その関連付け、ユーザープールとスタックの割り当てをチームごとの SQLite にリージョン別に保存する。イメージもストリーミングインスタンスもないため、イメージを使うフリートは拒否し、StartFleet は失敗の理由を FleetErrors に残してフリートを STOPPED のままにする。CreateStreamingURL は ResourceNotAvailableException で拒否し、DescribeSessions は常に空を返す。メールを送らないため、ユーザーの作成は MessageAction SUPPRESS だけを受け付ける。[操作と制限](../aws-workspaces-applications.md)

Amazon IVS のチャネルとストリームキーは、チームごとの SQLite の `aws_catalog_resources` に保存する。CreateChannel はチャネルとストリームキー 1 本を同じトランザクションで作成し、キーは 1 チャネル 1 本（公式クォータ）に制限する。参照中の録画設定や再生制限ポリシーの削除は ConflictException で拒否する。再生用公開鍵は P-384 の ECDSA 公開鍵だけを受け付け、指紋だけを保存する（リージョンごとに 3 個）。低遅延とリアルタイムの API は署名名とタグ操作のパスを共有するため、ARN の資源の種類でモデルを選ぶ。タグ付きの作成は、作成の操作に加えて、新しい資源への `ivs:TagResource`（チャットは `ivschat:TagResource`）も判定し、許可がなければ 403 で断って何も保存しない。録画設定、再生制限ポリシー、ステージ、エンコーダー設定、ストレージ設定、チャットのルームとログ設定の作成は、以前は作成の操作だけの許可で通っていたため、その許可だけを持つポリシーには `TagResource` を足す必要がある。インジェスト・トランスコード・再生のサーバーを持たないため、ライブ配信は一度も発生しない。GetStream・StopStream・PutMetadata は ChannelNotBroadcasting を返し、インジェストエンドポイントと再生 URL は返さない。[チャネル・キーと制限](../aws-ivs.md)

Amazon CloudSearch は、ドメインのテキスト索引フィールド（最大 8 個）とその配備済みコピー、文書（最大 1,024 件）をチームごとの SQLite に保存する。索引設定は IndexDocuments で配備されるまで保留され、文書の追加と検索は配備済みフィールドだけを対象とする。DocService と SearchService は、接続を受け付けた数値ループバックのソケットとリージョン・ドメイン・作成世代・用途を含むローカルパスで返し、削除・再作成されたドメインや別リージョン、用途違いのエンドポイントは拒否する。文書操作は `cloudsearch:document`、検索は `cloudsearch:search` を、ドメインの検索より前に評価する。text 以外のフィールド、構造化検索などの検索構文、XML バッチ、Suggest は 501 または明示エラーとする。[仕様](../aws-cloudsearch.md)

AWS Mainframe Modernization は、アプリケーションと各バージョンのインライン定義（JSON オブジェクト 1 個）をチームごとの SQLite に保存し、UpdateApplication ごとに次のバージョンを保存する。ランタイム環境は、ネイティブ EC2 のサブネットとセキュリティグループを作成トランザクション内で解決し、同じ VPC に属することを確認してから保存する。アプリケーションと環境はリージョンあたり 20 個（公式クォータ）までで、環境名はアカウント内で一意とする。CreateApplication は `iam:PassRole` と、タグ付きなら `m2:TagResource` も評価する。バッチジョブは、Go で書いた解釈器（`internal/aws/mainframe`）が JCL、COBOL、SORT、IDCAMS などの一部を実際に実行する。解釈器はファイル、ソケット、プロセスを開かず、手数、時間、メモリ、出力を 1 ジョブ 1 つの口座で数えて上限で止める。COBOL はバージョンの作成時に、JCL はジョブの受け付け時に調べ、対応しない文は名前を挙げて断る。ソースは作成者の S3 権限で一度だけ読み、バージョンごとに保存する。データセット、ジョブの状態、CloudWatch Logs への出力は、ジョブの終わりに 1 つのトランザクションで保存する。このため取り消したジョブは何も変えない。シミュレーターの停止で中断したジョブは一度だけ最初から実行し直す。UpdateEnvironment は保守時間帯を変更する。インスタンスタイプと高可用性構成の希望台数は、アプリケーションが配備されていない環境に限り変更する。強制更新、予約実行、エンジン更新は拒否する。コンパイル済みのプログラム、CICS、データベース、端末は持たず、ListEngineVersions、ListBatchJobRestartPoints、GetSignedBluinsightsUrl は 501 とする。コンソールでは Micro Focus 環境へのバージョンのデプロイ、アプリケーションの起動・停止、バッチジョブの実行・状態確認・キャンセルに同じ API を使用する。[仕様](../aws-mainframe-modernization.md)

AWS Entity Resolution は、ワークフロー作成・更新とジョブ開始時にロールへの `iam:PassRole` を検証する。スキーママッピングとルールベースのマッチングワークフローをチームごとの SQLite に保存する。`GenerateMatchId` は送信された 1 件のレコードを、同じワークフローが保持済みのレコードとマッチングキーの完全一致で照合し、グループ化と併合の結果とレコードをワークフローと共に保存する。マッチングジョブ（`StartMatchingJob`）は、ワークフローのロールでローカル S3 から入力ソースの CSV 形式の Glue テーブルを読み込み、ワークフローの全レコードを再グループ化して、出力パスの下に CSV の結果を 1 つ書き込む。ジョブは呼び出しが戻る前に SUCCEEDED または FAILED になり、失敗時はレコードと S3 を元に戻す。`GetMatchId` はレコードを保存せずにマッチ ID を返し、`BatchDeleteUniqueId` はレコードを削除して残りを再グループ化する。ID マッピング、ML・プロバイダーのワークフローは 501 または検証エラーで拒否する。[仕様と制限](../aws-entityresolution.md)
Amazon OpenSearch Service は、ドメインの設定レコード、インデックス（1 ドメイン最大 16 個、text と keyword のフィールド最大 16 個）、文書（1 インデックス最大 1,024 件）をチームごとの SQLite に保存する。CreateIndex・GetIndex・UpdateIndex・DeleteIndex はドメイン ARN で認可してから実行し、DescribeDomain は接続を受け付けた数値ループバックのソケットとリージョン・ドメイン・作成世代を含むローカルパスを Endpoint として返す。このエンドポイントは OpenSearch REST API の一部（`_doc` の登録・取得・削除と `_search`）だけを提供し、`es:ESHttp*` をドメイン ARN とパスで、呼び出し元の IAM ポリシーとドメインのアクセスポリシーを合わせて認可する（どちらかの明示的な拒否が優先し、どちらかの許可で足りる）。UpdateDomainConfig はオプションをその場で変更し、アクセスポリシーは次のリクエストから効く。ほかのオプションは記録だけで、評価できないアクセスポリシーは保存せずに拒否する。関連度スコアは計算しないため、検索は match_all、constant_score、filter だけの bool に限り、それ以外のクエリ、動的マッピング、文字列以外の値、`_bulk` などは明示的に拒否する。削除・再作成されたドメインや別リージョンのエンドポイントは 404 になる。クラスター、ノード、シャード、変更の進捗、タグ操作は提供しない。

Amazon OpenSearch Serverless は、`SEARCH` のコレクションと、暗号化・ネットワーク・データアクセスの各ポリシーをチームごとの SQLite に保存し、文書の保存と検索には OpenSearch Service と同じ文書ストアを使う。インデックスの所有者は、ドメインまたはコレクションの作成番号で決まるため、互いのインデックスは見えず、同じ名前で作り直したコレクションは空で始まる。BatchGetCollection は、リージョンとコレクション ID を含むローカルパスを collectionEndpoint として返す。エンドポイントへの要求は、署名名 `aoss` を確かめたあと、IAM の `aoss:APIAccessAll`（403）、公開ネットワークを許すネットワークポリシー（401）、インデックスへの権限を呼び出し元に与えるデータアクセスポリシー（403）の順に判定する。評価できないポリシー（KmsARN、VPC エンドポイント、SAML、モデルの規則、文書にないワイルドカード）は、保存する前に ValidationException で断る。`VECTORSEARCH`、`TIMESERIES`、VPC エンドポイント、SAML 設定、ライフサイクルポリシーは 501 で断る。


AWS Data Exchange は、所有する S3_SNAPSHOT データセットのリビジョンにアセットを保持し、IMPORT_ASSETS_FROM_S3 と EXPORT_ASSETS_TO_S3 のジョブで同一チーム・同一リージョンのローカル S3 とバイトをコピーする。ジョブは StartJob で完了する。転送元・転送先の不備や S3 オブジェクトへの権限拒否ではアセットや S3 に書かず ERROR を記録する。Data Exchange 操作自体の権限拒否は HTTP 403 で、ジョブを変更しない。転送中、コミット前にサーバーが要求の中断を検知したときは書き込みをロールバックし、ジョブは WAITING のままになる。確定済みリビジョンは de-finalize（Finalized=false）するまで読み取り専用で、ジョブは公式どおり作成から 90 日で参照できなくなる。AWS の上限（1 ジョブ 100 アセット等）とは別に、1 ジョブ 1〜4 アセット、1 アセット 1 MiB、1 リビジョン 32 アセット・64 ジョブ、リージョンごとにアセットとジョブ記録の合計 32 MiB をシミュレーター固有の上限とする。署名 URL、暗号化指定、他のジョブ種別、商品・購読・データ付与は未対応で HTTP 501 または ValidationException を返す。署名のない要求は X-Simulator-Service がないとローカル S3 に振り分けられ、`v1` はバケット名として不正なため InvalidBucketName になる。そのため組込 API リファレンスは X-Simulator-Service を必須・既定値 dataexchange として送り、Scalar の Send で SDK と同じ状態を読み書きする。[仕様と上限](../aws-data-exchange.md)
Amazon Personalize は、データセットインポートジョブがジョブのサービスロール（personalize.amazonaws.com を信頼し、オブジェクトへの s3:GetObject とバケットへの s3:ListBucket を許可するローカル IAM ロール）でローカル S3 の CSV を一つ読み、Interactions データセットのインタラクションとしてチームごとの SQLite に保存する。ソリューションは Popularity-Count レシピだけを受け付け、ソリューションバージョンの作成時に、データセットグループの Interactions データセットから（eventType があればその種類だけで）アイテムごとのユニークユーザー数を数えて順位付けし、上位 500 件を保存する。公式の最小学習データ（1,000 件、2 件以上のユーザー 25 人、その割合 1%）を満たさないときは CREATE FAILED とする。キャンペーンは ACTIVE なバージョンをデプロイし、personalize-runtime の GetRecommendations はそのバージョンの順位を全ユーザーに同じ順で返し、スコアは返さない。各ジョブとリソースは作成の呼び出し内で完了し、バックグラウンド処理は持たない。自動学習、AutoML、HPO、他のレシピ、フィルター適用、レコメンダー、バッチジョブ、イベントトラッカーは InvalidInputException または HTTP 501 UnknownOperationException で拒否する。[仕様と制限](../aws-personalize.md)

AWS Supply Chain（IAM の接頭辞は `scn`。Amazon Connect Decisions の公式文書が自分の API と書いている）は、データレイクを提供する。イベント、データ統合フロー、BOM の取り込みが届けたレコードを、データセットのスキーマで確かめてから、データセットの ARN を外部キーとするチームごとの SQLite 表へ保存する。フローは1秒ごとに見る処理が動かす。S3 のファイルやデータセットを短いトランザクションで読み、変換と検査は接続を持たずに行い、上限（1 回に 1 万件、8 MiB。シミュレーターの上限）を通ったレコードだけを、実行の記録と読み終えた位置と一緒に 1 つのトランザクションで保存する。その間にフローやデータセットが変わっていれば、保存せずにやり直す。フロー同士は依存の順に並べ、1 回の変更で各フローは 1 回だけ動き、循環するフローは作成時に断る。S3 の権限は、バケットポリシーが無いので、フローを最後に書いた人の現在の IAM ポリシーを実行のたびに評価する。ロールは ID も覚え、同じ名前で作り直したロールの権限では動かない。SparkSQL の変換と PARQUET は断る。[範囲と制限](../aws-supplychain.md)

[Amazon Connect Decisions の在庫不足画面](../aws-supplychain.md#track-a-shortage-in-amazon-connect-decisions) は、運営者が自分の権限で利用する。公式の管理 API は判断の操作を公開していないため、手動操作はシミュレーター専用の API で受け取る。既存のデータセット `default.stock_risks` から在庫が目標を下回る品目を取り出し、対応状況を保存する。レコードの連番を外部キーにし、元データを削除すると判断の記録も消える。同じ品目・目標の更新では、置換前の判断と置換後の在庫を同じトランザクションで照合する。手動で記録できるのは着手と対応済みまでで、解決には在庫の回復が必要になる。外部発注や予測は行わない。
Amazon Q Business は、ANONYMOUS アプリケーションのネイティブインデックスに、BatchPutDocument で受け取ったインラインのテキスト文書（PLAIN_TEXT、MD、CSV、JSON）を、インデックスの ARN を外部キーとするチームごとの SQLite 表へ同期的かつバッチ単位で原子的に保存する（1 インデックス最大 1,000 文書、本文合計 32 MiB はシミュレーターの上限）。SearchRelevantContent は NATIVE_INDEX リトリーバーが指すインデックスの文書を段落単位のパッセージに分け、属性フィルターを適用したうえで BM25 で順位付けし、文書 ID・タイトル・属性と `_source_uri` 由来の URI を付けて返す。文書操作はインデックスの ARN、検索はアプリケーションの ARN で、検索・読み取りより前に認可する。S3 データソースは、実行ロールの権限で手元の S3 を読み、増えた・変わった・消えた文書を 1 トランザクションでインデックスに反映する。ChatSync は、運用者が loopback の Ollama を有効にし、Amazon Q Business 用のモデルを割り当てたときだけ、検索した段落を渡して答え、渡した段落だけを出典として返す。宛先・時間・サイズ・同時実行の上限は Bedrock Runtime と同じ部品で守る。割り当てがなければ 501 とする。会話履歴はプロンプトと応答の保存になるため持たず、ストリームの Chat と会話操作は 501 とする。[仕様](../aws-qbusiness.md)

Amazon CodeCatalyst は、`--codecatalyst-fixture` で既存のスペース、プロジェクト、ワークフローのメタデータをチームの SQLite に一度だけ取り込む。データと取込記録を同じトランザクションで保存し、再起動時に削除済みのデータを復元しない。プロジェクトはスペース名とプロジェクト名で識別し、削除時には配下のワークフロー情報も削除する。SDK、コンソール、Scalar は `X-Simulator-Service: codecatalyst` を付けた REST JSON API を共有する。ローカルの運営者が `simulator-admin` を選択した場合だけ操作できる。外部の認証情報を受け付けず、リポジトリの取得やワークフローの実行は行わない。[設定例と対応操作](../aws-codecatalyst.md)

Claude Platform on AWS は、workspace とファイルをチームごとの SQLite に保存する。入口は、署名のサービス名 `aws-external-anthropic` と `/v1/` のパスで選び、認証は既存の利用者トークンと演習用 identity をそのまま使う。API キー、Bearer、一時的な AWS 資格情報は 401 で断る。IAM の評価は対象の検索と同じトランザクションで行い、権限がなければ、対象があってもなくても同じ 403 を返す。workspace はリージョンごと、ファイルは workspace ごとに分かれ、期限の切れたファイルの本文は次のファイル操作で消す。未実装の API は 501 で断る。認証済みの通常のコンソールでは、SDK と同じ API で workspace の作成・参照・名前とタグの変更・アーカイブを行う。モデル一覧は運営者が指定したローカルモデルの割り当てを示す。推論は既定で無効であり、画面からは実行しない。[範囲](../aws-claude-platform.md)。



AWS Savings Plans は、プランと状態・タグ・clientToken を、チームごとの SQLite に保存する。AWS の価格データである提供内容（オファリング）と料金は公式 API で作成できないため、本体は何も持たず、オペレーターが `--savingsplans-offerings-file` で渡す合成データの JSON だけを起動時に厳密に検証して読み込む（不正なファイルは起動を止め、一部だけ読むことはない）。購入は記録のみで支払い・請求・割引は扱わない。同じファイルに合成の時間別使用量があるときだけ、Cost Explorer の GetSavingsPlansUtilization と GetSavingsPlansUtilizationDetails が、保存済みプランの約定額に対する利用率を計算して返す（使用量がなければ DataUnavailableException）。状態は常にエンジンの時計で読み取り時に評価する。公式モデルの 10 操作を提供し、グローバルサービスとして us-east-1 の署名のみ受け付ける。[仕様](../aws-savings-plans.md)

AWS Launch Wizard は、デプロイとそのイベント・タグをリージョンごとにチームの SQLite に保存する。ワークロードとデプロイパターンは AWS が所有するカタログで公式 API では作成できないため、本体は何も持たず、オペレーターが `--launchwizard-workloads-file` で渡すローカルのワークロード定義 JSON だけを起動時に厳密に検証して読み込む（不正なファイルは起動を止める）。CreateDeployment は選択したパターンの仕様項目（名前・許可値・条件付き必須）で specifications を検証し、dryRun は DryRunOperation を返して何も保存しない。実際のプロビジョニングは行わないため、受け付けたデプロイは常に FAILED と、その理由を記した ResourceProvisioning イベントで記録し、DeleteDeployment は即座に削除して DELETED を返す。アクティブなデプロイはリージョンごとに公式クォータの 75 件まで。公式モデルの 12 操作を提供する。[仕様](../aws-launch-wizard.md)

AWS Control Tower は、有効化したコントロール（enabled control）・タグ・操作履歴を、チームごとの SQLite にリージョン別のガバナンス記録として保存する。対象はネイティブ AWS Organizations ストアに実在する OU だけで、コントロールは AWS 所有の Control Catalog の代わりにオペレーターが `--controlcatalog-controls-file` で渡す合成データの JSON（公式 GetControl 出力形で起動時に厳密検証）から読み込み、AWS Control Catalog の ListControls と GetControl もこのファイルを返す。有効化は記録のみで SCP・Config ルール・フックのデプロイや強制、ドリフト検査は行わず、操作はその場で SUCCEEDED となり、操作履歴は 90 日間をエンジンの時計で読み取り時に評価する。ランディングゾーンもアカウントに 1 つの記録として保存し、アカウント・スタック・ロール・サービス統合は作らない。操作はその場で終わり、マニフェストが求めるものがあれば FAILED とし、作らなかった部分を statusMessage に書く。何も求めない 4.0 のランディングゾーンだけが SUCCEEDED になる。Control Catalog のドメイン・目的・共通コントロールも同じファイルに書いたものだけを返す。AWSControlTowerBaseline を OU に有効化すると OU の登録を記録し、ネイティブ Organizations ストアでその OU に属するメンバーアカウントを子の enabled baseline として返す。アカウントには何もデプロイしないため、登録・更新・リセットの操作と enabled baseline の状態は FAILED とし、理由を statusMessage に書く。ほかのベースラインは有効化できない。[仕様](../aws-control-tower.md)

AWS Health は、イベント・イベントタイプ・影響を受けるエンティティが AWS の所有するデータで、公式 API に作成操作がないため、本体は何も持たない。オペレーターが `--health-events-file` で渡す合成データの JSON だけを起動時に厳密に検証して読み込み（不正なファイルやシミュレーターが提供しないリージョンのイベントは状態を開く前に起動を止める）、チームの SQLite には何も書かない。PUBLIC イベントはアカウントに見え、ACCOUNT_SPECIFIC イベントは affectedAccounts にシミュレーターのアカウントがあるときだけ、エンティティは自アカウントのものだけを返す。状態（upcoming/open/closed）と lastUpdatedTime は読み取りごとにエンジンの時計で評価し、終了から 90 日を過ぎた closed イベントは返さない。DescribeEvents など 6 操作を提供し、組織ビュー（ForOrganization 系と Enable/Disable/DescribeHealthServiceStatusForOrganization）は 501 を返す。グローバルサービスとして us-east-1 の署名を受け付ける。[仕様](../aws-health.md)

AWS Trusted Advisor のチェック、推奨事項、リソースの検出結果は AWS が実アカウントから作るデータで、公式 API に作成操作がない。本体は、基準が公開されている 2 つのチェック（HCP4007jGY: 特定ポートの無制限アクセス、R365s2Qddf: S3 バケットのバージョニング）だけを、自分のセキュリティグループと S3 バケットに対して読み取りのたびに評価し、結果を保存しない。ほかのチェックは実行しない。オペレーターは `--trustedadvisor-data-file` で合成データの JSON を追加でき、起動時に厳密に検証して読み込む（不正なファイルは起動を止める）。すべてのチェックとリソースはメタデータ `simulatorProvenance` に出どころを持ち、評価した推奨事項の ID は `simulator-evaluated-` で始まる。ファイルはこの ID もメタデータも使えないので、両者は混同できない。保存するのは呼び出し側が書く状態、すなわち優先推奨事項のライフサイクル（ユーザーガイドのコンソール操作に沿った遷移だけを許す）と標準推奨事項のリソース除外だけで、チームごとの SQLite に保存して再起動後も保つ。状態は API リファレンスの記述どおりグローバルで、エンドポイントのある 6 リージョンで共有し、他のリージョンの署名は拒否する。組織向けの 5 操作は HTTP 501 のままとする。[仕様](../aws-trusted-advisor.md)

AWS Compute Optimizer は、リージョンごとの登録状態（オプトイン）だけをチームごとの SQLite に保存する。推奨事項は AWS が CloudWatch メトリクスを分析した結果であり、公式 API には利用率データを投入する操作も推奨事項を作成する操作もないため、本体は分析を行わず、ローカルの EC2 や CloudWatch の状態も読まない。オペレーターが `--compute-optimizer-recommendations-file` で渡す合成データの JSON（出所の記載が必須）だけを起動時に厳密に検証して読み込み、件数・出所・SHA-256 を起動時に出力する。公式モデル 28 操作のうち `GetEnrollmentStatus`、`UpdateEnrollmentStatus`、`GetEC2InstanceRecommendations` の 3 操作を提供し、残りは HTTP 501 を返す。推奨事項はリージョンがオプトイン済みのときだけ返し、利用率は各メトリクスのサンプルの最大値（Maximum）として返す。認可は `compute-optimizer:<操作名>` をリソース `*` で評価し、登録状態の確認より前に行う。詳細は [docs/aws-compute-optimizer.md](../aws-compute-optimizer.md)。

Amazon Inspector は Lambda 標準スキャンだけを行う。有効な間、`ListCoverage` と `ListFindings` は同じ transaction の中で、自前の Lambda ストアの関数のうち前回から変わったものだけをスキャンしてから答える。スキャンは ZIP 内の `requirements.txt` と `*.dist-info/METADATA` のバージョンを、オペレーターが `--inspector-vulnerability-file` で渡す JSON（起動時に厳密検証し、不正なら起動を止める）の影響範囲と PEP 440 で比較する。検出結果はファイル名・バージョン・SHA-256 を根拠として示し、AWS の脆弱性データベースとは名乗らない。ファイルがなければ何も検出せず、カバレッジが理由を示す。このため Lambda の ZIP は Python ソースに加えて、実行されないパッケージのメタデータを受け入れる。EC2・ECR・コードのスキャンは名前を挙げて拒否する。詳細は [Amazon Inspector](../aws-inspector.md) に記す。

AWS Continuum はプレビューの供給網の機能だけを扱う。パッケージの判定は、悪性パッケージの基準、チームの方針、有効な例外、オペレーターが `--continuum-package-file` で渡す JSON（起動時に厳密検証し、不正なら起動を止める）だけから計算する。脆弱性・マルウェア・評価の情報は持たず、作らない。判定は専用の表に1行で残し、後から方針や例外が変わっても書き換えない。行には当たった記録の件数も残し、応答ヘッダーで返すので、情報が無い許可と調べた許可を区別できる。例外は名前を挙げた規則とパッケージだけを外し、基準は基準への例外でだけ外れる。形の正しくないパッケージ URL は、どの規則にも当たらず許可になるのを避けるため断る。環境、コードのスキャン、検出結果、修正、侵入試験は HTTP 501 を返す。詳細は [AWS Continuum](../aws-continuum.md) に記す。

AWS Ground Station の衛星と地上局は公式 API に作成操作がないため、オペレーターが `--ground-station-data-file` で渡す合成データの JSON（起動時に公式の形で厳密検証し、不正なら起動を止める）だけを返す。コンタクトはチームごとの SQLite に予約として保存する。アンテナがないので、開始時刻を過ぎたコンタクトは読み取り時に `AWS_FAILED` と理由になり、`PASS` や `COMPLETED` にはならない。詳細は [AWS Ground Station](../aws-ground-station.md) に記す。

AWS Artifact は、AWS が公開するコンプライアンスレポートと、アカウントが承諾して初めて存在するカスタマー契約を扱うが、固定した公式モデル（botocore 1.41.6）にはどちらも作成する操作がない。そのため本体は何も持たず、オペレーターが `--artifact-documents-file` で渡す合成データの JSON だけを起動時に公式の `ReportDetail` と `CustomerAgreementSummary` の形に照らして全体検証し、読み取り専用で保持する（不正なファイルは起動を止め、SQLite には書かない）。`ListReports`、`GetReportMetadata`、`ListCustomerAgreements` はこのファイルをファイル順で返し、ページトークンは操作とファイル内容に結び付ける。認可は応答より先に行い、`GetReportMetadata` はレポート ARN（`arn:aws:artifact:us-east-1::report/<id>:<version>`）で評価する。`reportVersion` を指定した場合は、保持の有無にかかわらずそのバージョンの ARN で評価する。省略した場合は、保持しているバージョンの ARN が許可されたときだけメタデータを返し、それ以外の呼び出し元と、保持していないレポートへのすべての呼び出し元には、バージョンを `*` とした ARN の評価結果（許可なら 404、そうでなければ 403）で答える。この ARN は保持内容に依存しないので、読めない呼び出し元への応答はレポートの有無で変わらない（保持しているが読めないレポートが 404 になることがある）。バージョン省略時にどの ARN で評価するかは AWS の文書に記載がなく、この規則はシミュレーターの選択である。レポートには条項と本文（テキストまたは PDF）を両方そろえて添えられる。`GetTermForReport` は条項トークンと条項の URL を、`GetReport` はそのトークンを受け取って本文の URL を返す。AWS は署名付き S3 URL を返すが、本体は要求を受けた数値ループバックのリスナー自身の URL（`/_simulator/artifact/documents/<seal>`）を返す。トークンは呼び出し元とレポートに結び付き 15 分、URL は 5 分で失効する（公式に記載がないため、期間と再利用の可否はシミュレーターの選択）。どちらもプロセスごとの鍵で署名して保存しないので、再起動で無効になる。この URL は署名付き URL と同じく URL 自体が資格情報なので、アクセストークンなしで応答する。開けるのはオペレーターが渡した文書 1 件だけである。契約の承諾・終了、レポートのバージョン一覧などは現行の API リファレンスにはあるが固定モデルにないため提供しない。保存するのは通知設定だけで、通知は送らない。詳細は [AWS Artifact](../aws-artifact.md)。

Amazon Managed Blockchain は、Hyperledger Fabric のネットワーク、最初のメンバー、ピアノードのコントロールプレーンだけをチームごとの SQLite に保存する。台帳・ピア・認証局は動作しないためトランザクションは存在せず、台帳照会を担う別サービスは実装しない。メンバーの追加と削除は提案と投票で行い、提案作成時のメンバーが一度ずつ投票し、ネットワークの ApprovalThresholdPolicy（閾値と比較演算子）を投票のたびに評価して承認・否決を決め、期限切れはエンジン時計で読み取り時に判定する。承認された招待は同じアカウントの招待として CreateMember で受諾または RejectInvitation で拒否でき、他アカウントへの招待は提案の記録にだけ残る。最後のメンバーの削除がネットワークと提案・招待の削除を兼ねる。[仕様と制限](../aws-managed-blockchain.md)

Amazon Simple Workflow Service は、ドメイン、ワークフロー／アクティビティタイプ、実行、履歴イベント、決定タスクとアクティビティタスクをチームごとの SQLite にリージョン別に保存する。決定は ScheduleLambdaFunction 以外の 12 種類を実行する。タイマー、アクティビティの取り消し要求、同じドメインの別の実行へのシグナルと取り消し要求、子ワークフロー、新しい実行としての継続を含む。ScheduleLambdaFunction と sticky の taskList は全体を ValidationException で拒否する。別の実行への効果は、1 回の応答の決定をすべて記録したあとに、同じトランザクションで適用する。バックグラウンドワーカーは持たず、タイムアウトと保持期間は次に読み書きされた時点の注入時計で確定する。ポーリングは接続を保持せず即座に空の結果を返す。[操作と制限](../aws-swf.md)

Amazon Cloud Directory は、開発スキーマとファセット、公開スキーマ、ディレクトリ、オブジェクトとその型付き属性、名前付きの親子リンクをチームごとの SQLite にリージョン別に保存する。ディレクトリは公開スキーマを適用スキーマとしてコピーしてルートノードとともに作成し、ENABLED・DISABLED・DELETED の状態は API リファレンスどおりに遷移する。オブジェクトはパスまたはオブジェクト識別子で参照し、ノードの親は 1 つ、リーフノードは子を持たない、ルートは子にならない、自分の下には付けない、同じ親の下でリンク名は一意、パスの深さは 15 リンクまで、という規則を書き込みトランザクション内で検査する。別のディレクトリのオブジェクトは見つからない。インデックス、ポリシー、型付きリンク、バッチ操作、インプレースのスキーマ更新は未対応で HTTP 501 を返す。AWS は新規顧客の受付を終了しており、2027 年 7 月 24 日にサポートを終了する。[操作と制限](../aws-clouddirectory.md)

AWS Marketplace Catalog API は、us-east-1 の AWSMarketplace カタログに限り、SaaSProduct@1.0 エンティティと変更セットをチームごとの SQLite に保存する。StartChangeSet は CreateProduct と UpdateInformation だけを受け付け、それ以外の変更タイプ、エンティティタイプ、Intent VALIDATE は何も保存せず ValidationException で拒否する。変更セットは 10 秒間（シミュレーターの選択）PREPARING のまま対象エンティティをロックし、その間だけ取り消せる。期限後の次のリクエストが注入時計で期限時刻に確定させ、全変更を一括で適用する（SUCCEEDED）か、文書化された非同期エラーで何も適用しない（FAILED）。製品は Draft のまま公開・価格設定・購入されない。確定済みの製品コードを使い、チームごとに架空の購入者 1 人が 1 製品につき 1 回、無料トライアルを申し込める。Agreement API は未承諾の依頼を 24 時間保持し、承諾で 7 日間有効な契約にする。購入者と販売者の Entitlement API は同じ契約行から利用権を読み、取消または期限切れで同時に失効させる。請求や外部ライセンスの発行は行わない。リソースポリシー操作は HTTP 501 を返す。[操作と制限](../aws-marketplace-catalog.md)

Amazon Elastic VMware Service は、環境の作成リクエストを公式モデルと文書化された規則（VLAN CIDR の範囲と重複、ホスト名の一意性、リージョンあたり 3 環境のクォータなど）で検証し、チームごとの SQLite にリージョン別に保存する。`vcfVersion` が `SELF_DEPLOYED` の環境は、同じトランザクションで 10 個の VLAN サブネットをシミュレーターの EC2 に作り、CREATED になる。呼び出し元には `ec2:CreateSubnet` も求める。環境の削除は、VLAN サブネットをルートテーブルの関連付けと一緒に消す。ベアメタルホストは無いため、追加したホストは CREATE_FAILED として記録し、削除するまで環境を消せない。VCF バージョンを指定した環境は何もデプロイしないため CREATING のままで、ホストと VLAN の操作は初期化中の環境に対する ValidationException を返す。以前の版が保存した環境も CREATING のまま読む。Elastic IP の関連付け、アカウント設定、コネクター、エンタイトルメントは HTTP 501 で拒否する。[操作と制限](../aws-evs.md)

AWS Network Security Manager は、ルール、テンプレート、ポリシー、スコープ、デプロイを、下書きとバージョンを含めてチームごとの SQLite にリージョン別に保存する。公開したデプロイのポリシーは、設定ごとに優先度の数が最も小さいものの値で統合し、対象の API Gateway REST ステージにサービスの web ACL として関連付ける。要求を通すか断るかは、既存の AWS WAF の評価が決める。評価は作成・公開・削除と同じトランザクション、同期の状態とカバレッジを返す操作、毎秒の確認で行い、web ACL は毎回、統合した設定だけから作り直す。サービスの web ACL は `aws_nsm_web_acls` に記録したものだけを変更・削除し、利用者の web ACL は `existingCustomerWebACLResolution` に従う。サービスの web ACL が付いたステージは、トリガーが関連付けを外すため削除できる。AWS WAF が適用できない設定と、ほかのリソースタイプは公開時に ValidationException で拒否し、組織の管理者の操作は HTTP 501 で拒否する。[操作と制限](../aws-network-security-manager.md)

Amazon WorkSpaces Core Managed Instances は WorkSpaces Instances API（workspaces-instances）として実装し、WorkSpace インスタンスとボリュームの記録をチームごとの SQLite にリージョン別に保存する。インスタンスは作成後 3 秒間 ALLOCATING の後 ALLOCATED になり、削除すると DEALLOCATING を経て DEALLOCATED になる（状態はエンジンの時計で読み取り時に評価し、時間はシミュレーターの選択）。公式のクォータ（リージョンあたり 1,000 インスタンス、ALLOCATING は同時に 700）を書き込みトランザクション内で数え、ボリュームは ALLOCATED のインスタンスにだけ空きデバイス名で関連付ける。EC2 インスタンスと EBS ボリュームは作らないため、ManagedInstance の起動設定とボリュームのサイズや種類などは ValidationException で拒否し、対応する一覧のない ListInstanceTypes は HTTP 501 で拒否する。ディレクトリ連携は WorkSpaces API（#142）の範囲であり、この API にはない。[操作と制限](../aws-workspaces-instances.md)

AWS End User Messaging Social は、Meta の埋め込みサインアップの代わりにローカルのサインアップ用フィクスチャ（予約トークン tcsim-local-whatsapp-signup-NN と架空用の 555-01NN 番号）で WhatsApp Business Account と電話番号を連携し、イベント送信先とタグとともにチームごとの SQLite にリージョン別に保存する。Meta が返す名前や品質評価は作らず空文字にする。連携数は公式の既定クォータであるリージョンあたり 25 件に制限する。SendWhatsAppMessage のテキストメッセージは Meta へ渡さず、チームの管理者が読み取り・消去するローカルの記録先に保存する。管理者が与えた顧客からのメッセージは、トピックポリシーが許す場合だけ、公式の形式のイベントとしてアカウントの SNS トピックへ記録と同じトランザクションで発行する。Meta と Connect へは一切接続せず、メディアとテンプレートは HTTP 501 で拒否する。[操作と制限](../aws-socialmessaging.md)

AWS CodePipeline は、パイプライン宣言とその過去バージョン、実行、ステージへの進入、アクション実行をチームごとの SQLite にリージョン別に保存する。StartPipelineExecution が実行するのは、Amazon S3 ソース、GitHub 接続のソース、AWS CodeBuild、Extract を false にした Amazon S3 デプロイ、手動承認だけで構成された SUPERSEDED または QUEUED モードの宣言に限り、それ以外は ValidationException で拒否して何も記録しない。S3 アクションはリクエストのトランザクション内で、パイプラインのロール（ローカル IAM に存在し codepipeline.amazonaws.com を信頼するもの）のポリシーを評価したうえで、ローカル S3 のオブジェクトをアーティファクトバケット経由でデプロイ先へコピーする。承認のタイムアウト（既定 7 日）はそのパイプラインへの次のリクエストがエンジンの時計と比較して確定する。GitHub 接続のソースはトランザクションの外で読み、ブランチとタグを 10 秒ごとに比べて、変わればパイプラインを開始する。onFailure の RETRY は失敗したステージを 1 回だけ自動で再試行する。状態の変化は同じトランザクションで記録し、コミット後に EventBridge のイベントと通知として送る。ステージ遷移の無効化、手動のリトライ、ロールバック、ジョブワーカー、Webhook の API、カスタムアクションは HTTP 501 のままである。詳細は docs/aws-codepipeline.md。

AWS を有効にしたネイティブ Rust 版も、CodePipeline の同じ操作に対応する。AWS Emulator と併用すると、そのスタックが持つパイプラインを実行し、ビルドを始め、状態の変化に一致する EventBridge のルールの関数とトピックを呼ぶ。併用しないときは、状態の変化を記録するだけで送らない。

Amazon Athena は、ワークグループとデータカタログの設定に加えて、クエリ実行（StartQueryExecution、GetQueryExecution、StopQueryExecution、GetQueryResults、ListQueryExecutions）をチームごとの SQLite にリージョン別に保存する。実行できるのはシミュレーター同梱の組み込みテーブル SimulatorLocal.demo.sales に対する SELECT の限定サブセットだけで、組み込み SQLite が評価する。管理されたクエリ結果を有効にしたワークグループだけが対象で、S3 の出力先、Glue、フェデレーションカタログ、KMS 暗号化、サブセット外の SQL は InvalidRequestException で拒否する。実行状態は保存した送信時刻・取消時刻とエンジンの時計から読み取りごとに算出し、バックグラウンド処理は持たない。結果は完了から 24 時間、履歴は 45 日で読めなくなる。詳細と未検証事項は docs/aws-athena.md に記載する。

AWS Config は、リージョンごとに 1 つのカスタマー管理レコーダー、配信チャネル、設定項目、マネージドルール REQUIRED_TAGS とその評価結果をチームごとの SQLite に保存する。バックグラウンド処理は持たず、レコーダーの稼働中に記録状態を読み書きする AWS Config リクエストの書き込みトランザクション内で記録パスを実行し、カタログに保存された 8 種類のリソース（ACM 証明書、Athena ワークグループ、CloudTrail 証跡、CodeBuild プロジェクト、EventBridge イベントバス、RDS DB サブネットグループ、Redshift のパラメータグループとサブネットグループ）の作成・変更・削除を、そのリクエストのエンジン時刻を取得時刻とする設定項目として記録する。2 回のパスの間の変更は後のパス時点の状態にまとめられる。`configuration` は所有サービスが保存している JSON 文書であり、AWS Config のリソーススキーマではない。配信チャネルは開始の前提条件として保存するだけで、S3 や SNS への配信は行わない。ルールは REQUIRED_TAGS のみ作成でき、カスタム Lambda ルール、カスタムポリシールール、その他のマネージドルールは `InvalidParameterValueException` で拒否する。評価は各ライブリソースの最後に記録された設定項目のタグに対して行う。DAILY 記録、サービスリンクレコーダー、適合パック、修復、アグリゲーター、高度なクエリの実行は未対応で、未バインドの操作は HTTP 501 を返す。操作ごとの認可、エラー、制限は [docs/aws-config.md](../aws-config.md) に記載する。

Amazon Neptune Analytics（neptune-graph API）は、グラフ、グラフスナップショット、タグとグラフデータをチームごとの SQLite にリージョン別に保存する。CREATING、STOPPING などの遷移はバックグラウンドワーカーを持たず、要求時にエンジンの時計で 2 秒後に確定する（シミュレーターの選択）。グラフ 10 個とスナップショット 50 個の既定クォータ、削除保護、停止は AVAILABLE からのみ・起動は STOPPED からのみという文書化された規則を守る。ExecuteQuery は openCypher のサブセット（MATCH、WHERE、CREATE、SET、DELETE、RETURN）を同期的に評価し、ReadDataViaQuery・WriteDataViaQuery・DeleteDataViaQuery をクエリの種類ごとに先に評価する。サブセット外の構文はグラフを読む前に ValidationException で拒否し、拒否・失敗したクエリは何も変えない。スナップショットは作成時点のデータの複製で、復元は新しいグラフへ複製する。インポート・エクスポートタスク、プライベートエンドポイント、クエリ一覧は HTTP 501 で拒否する。Neptune Database の DB クラスターと DB インスタンスは引き続き RDS 仕様の構成レコードであり、DB クラスタースナップショットと neptunedata データプレーンは提供しない。[操作と制限](../aws-neptune.md)

Amazon Verified Permissions は、ポリシーストアごとにスキーマと静的 Cedar ポリシーを SQLite に保存し、リポジトリ内の Go 実装による限定的な Cedar サブセットで IsAuthorized と BatchIsAuthorized を評価する。サブセット外のポリシーとスキーマは作成・更新時に拒否して保存せず、ポリシーテンプレート、ID ソース、トークン系操作は HTTP 501 を返す。評価は Cedar の意味論に従い、既定は拒否、forbid が permit に優先する。[サブセットと制限](../aws-verifiedpermissions.md)

[AWS CloudHSM](../aws-cloudhsm.md) は、クラスター、HSM の台帳、バックアップをカタログの行としてチームの SQLite に保存する。HSM は存在せず、クラスターは鍵を保護しない。暗号操作とクライアントの接続先はなく、HSM は CREATE_IN_PROGRESS、クラスターは INITIALIZED で止まり、ACTIVE にはならない。クラスターのサブネットは、同じトランザクションでネイティブの EC2 ストアに照らして検証する。証明書署名要求は、直後に破棄する P-256 の鍵で署名する。InitializeCluster は、署名済み証明書の公開鍵が要求と一致することと、エンジンの時計の時点で信頼アンカーまで検証できることを Go の crypto/x509 で確かめ、拒否したときは何も変えない。バックアップの保持期間と 7 日間の復元期限は、CloudHSM のリクエストが届くたびに、そのリージョンのバックアップへエンジンの時計で適用する（バックグラウンド処理なし）。リソースポリシーによる共有は、チームのアカウントが 1 つだけなので HTTP 501 で拒否する。

AWS Payment Cryptography は、コントロールプレーン（payment-cryptography）とデータプレーン（payment-cryptography-data）の 2 つの公式モデルを、チームごとの SQLite にあるリージョン別のキー、タグ、エイリアスの 3 テーブルで提供する。CreateKey は公式ユーザーガイドの対称キーの属性表にある組み合わせだけを受け付け、OS の乱数で生成したキーマテリアルを保存する。HSM ではなく、PCI の保証はない。キーマテリアルを返す操作はない。キーの状態は保存せず、削除期限とエンジンの時計から読み取りのたびに導出する（バックグラウンド処理なし）。削除完了後 30 日間は DELETE_COMPLETE として報告し（保持期間はシミュレーターの選択）、マテリアルとタグは同じリージョンの次の CreateKey が消去する。データプレーンは TDES/AES の ECB・CBC、HMAC、CMAC、CVV/CVV2 を、NIST・RFC の既知解テストで検証した実装で計算する。非対称キー、インポート／エクスポート、レプリケーション、PIN、DUKPT、EMV は 501 または ValidationException で拒否する。IAM はキー ARN と、エイリアス経由の場合はエイリアス ARN の両方で評価し、コントロールプレーンの AccessDeniedException は API リファレンスどおり HTTP 400 で返す。以前のリリースが共有カタログ行として保存したエイリアスは起動時に未割り当てのエイリアスとして移行する。

Amazon Macie は、1 回限りの分類ジョブを CreateClassificationJob のリクエスト内で実行する。同じ Region のローカル S3 バケットにある `.htm`、`.html`、`.txt`、`.xml`、`.yaml`、`.yml` のテキストオブジェクト（1 MiB 以下、UTF-8）へカスタムデータ識別子の正規表現、キーワード、最大一致距離、無視語を適用し、しきい値に達したオブジェクトごとに `SensitiveData:S3Object/CustomIdentifier` の検出結果をジョブと同じトランザクションで保存する。ジョブは作成時点で COMPLETE になり、バックグラウンド処理は持たない。検出結果は 90 日間保持し、読み取り時にエンジンの時計で判定する。マネージドデータ識別子、定期ジョブ、許可リストの適用、ポリシー検出結果、Macie セッションは実装せず、対象外の入力は ValidationException、未実装の操作は 501 で拒否する。詳細は [docs/aws-macie.md](../aws-macie.md) を参照。

AWS Signer は Notation プロファイルの SignPayload を実装する。プロファイルごとに最初の署名時に生成する ECDSA P-384 の鍵を SQLite に保存し、返す署名は同梱の証明書でオフライン検証できる。署名ジョブは署名の有効期限から 6 か月後まで（エンジンの時計で読み取り時に判定）保持し、ジョブとプロファイルの取り消しを記録する。プロファイルの取り消しの有効時刻は未来を指定できず、繰り返しによって前にだけ動かせる。シミュレーターが適用できない overrides と範囲外の署名有効期間は作成時に拒否する。StartSigningJob は、バージョニングを有効にしたローカル S3 バケットの zip を AWS Lambda 用プロファイルで署名し、署名済みの zip をローカル S3 に書く。ジョブとオブジェクトは同じトランザクションで確定し、拒否した要求はどちらも残さない。署名の格納形式はシミュレーター独自で、AWS の検証には使えない。プラットフォーム一覧とプロファイル権限は実装せず 501 を返す。[操作と制限](../aws-signer.md)

AWS Backup は、ボールト・バックアッププラン（バージョン）・リソース選択・バックアップジョブ・復元ジョブ・復旧ポイントを、チームごとの SQLite にリージョン単位で保存する。シミュレーターが自ら保持し、かつ AWS Backup の対象である Amazon Timestream for LiveAnalytics のテーブルだけをバックアップでき、StartBackupJob はリクエスト内でその時点のレコードを復旧ポイントへコピーして完了する。StartRestoreJob は既存データベースの新しいテーブルへコピーを書き込み、データベースがない・テーブルが既にある・上限を超える場合は FAILED のジョブを記録し、savepoint を戻して他を変えない。保持期間（コールドストレージへの移行と削除）は常にエンジンの時計で読み取り時に評価し、期限切れの復旧ポイントは読み取りから消え、次の書き込みで物理的に削除する。プランのスケジュールはジョブを開始せず、他のリソース種別・コピー・スキャン・StopBackupJob などは拒否または HTTP 501 とする。[仕様](../aws-backup.md)

AWS Outposts は、サイトと Outpost を SQLite の保存レコードとして管理する。サイトの住所とラック物理プロパティを保存し、Outpost は存在するサイトを必須とする。ハードウェアの発注・出荷・設置は行わず、旧版が保存した行はそのまま読み取れる。ListAssets と ListAssetInstances は Region 内の保存済み Outpost を認可してから引き、設置されたハードウェアがないため空の一覧を返す。カタログ、注文、キャパシティタスクは AWS のデータや設置済みの容量を必要とするため 501 のままとする。[保存と認可の仕様](../aws-outposts.md)

Amazon WorkMail は、組織、ユーザー、メールボックスのメタデータを SQLite に保存する。新しい組織は作成時点で Active となり、テスト用メールドメイン <alias>.awsapps.com を持つ。ユーザーの作成、有効化（RegisterToWorkMail）、無効化、削除、メールボックスのクォータ変更は組織の ARN で認可し、組織が存在して Active であることを確かめてから行う。メールの受信・保存・送信は行わず、メールボックスのサイズは常に 0 MB である。旧版が保存した Creating の組織はそのまま読み取れるが、そのユーザーは管理できない。[ユーザーとメールボックスの仕様](../aws-workmail.md)

AWS Wickr は、ネットワーク、セキュリティグループ、ユーザー、ボットと、それらの設定を SQLite に保存する。ネットワークは既定のセキュリティグループを1つ持って始まり、ネットワークの削除は中のものをすべて削除する。操作はネットワークの ARN で認可し、ネットワークが存在するかどうかはその後に答える。Wickr のクライアントは接続できないため、メッセージ・通話・端末はなく、招待メールも送らず、新しいユーザーとボットは招待中のままとなる。ボットのパスワードは保存しない。外部の ID プロバイダー、OpenTDF、データ保持ボットの操作は HTTP 501 で断る。モデルは botocore 1.45.8 から取り込む。[ネットワークとユーザーの仕様](../aws-wickr.md)

Amazon Detective は、リージョンごとに 1 つの動作グラフと、管理者アカウントが招待したメンバーアカウントを SQLite に保存する。招待は同じチームのローカル AWS Organizations アカウント台帳と照合し、ID とメールアドレスが一致すれば INVITED、一致しなければ VERIFICATION_FAILED とする。メールは送信せず、メンバー側の応答とデータソースパッケージは扱わない（HTTP 501）。調査は、動作グラフの作成後に記録された CloudTrail イベントと、そこから作られた GuardDuty の検出結果だけを読み、シミュレーター独自の規則で指標を示す。AWS が公開していない重大度は返さない。[保存と認可の仕様](../aws-detective.md)

Amazon Keyspaces (for Apache Cassandra) は、キースペース、テーブルのスキーマと設定、ユーザー定義型、タグをチームごとの SQLite にリージョン別に保存する。型の参照は同じキースペース内で解決し、使用中の型は削除できない。公式のクォータと IAM アクション（読み取りは system キースペースへの Select）を適用する。キースペースのあるリージョンごとに CQL の[ローカルポート](../local-ports.md)を開き、限られた文で行を読み書きする。行は同じ SQLite に保存し、テーブルと共に消える。[操作と制限](../aws-keyspaces.md)

Amazon MQ は、ブローカーの設定とライフサイクルだけをチームごとの SQLite に保存する。コンソールではブローカーの操作と設定の一覧・作成・詳細表示をタブで切り替える。エンジンバージョンと自動マイナーアップグレードを変更でき、再起動待ちの値と適用済みの値を区別して表示する。設定のリビジョン、ブローカー、ActiveMQ ユーザーを扱い、ブローカーの状態は保存せず読み取り時のエンジン時計から評価する。エンジンのバージョンを下げる更新は拒否し、自動更新を無効にできるかは現在と適用待ちの両バージョンで判定する。ブローカーのエンドポイント、Web コンソール URL、メッセージ転送は提供せず、パスワードは検証後に破棄する。メッセージ配送は未実装で、LDAP、CloudWatch ログ、データレプリケーションは拒否する。[仕様](../aws-mq.md)

AWS IoT SiteWise は、アセットモデル、アセット、アセットの関連付け、アセットプロパティ値をチームごとの SQLite に保存する。モデルとアセットの状態は保存せず、読み取り時のエンジン時計から CREATING を経て ACTIVE と評価する。BatchPutAssetPropertyValue はエントリごとに認可し、[-7 日, +10 分] の時刻範囲、データ型、品質、同一時刻の上書き、文書化された 1 秒あたりの上限を検査して保存し、GetAssetPropertyValue と GetAssetPropertyValueHistory は保存した値から答える。変換やメトリクスの数式、複合モデル、外部 ID、プロパティエイリアス、集計、他の AWS サービスへの転送は提供せず拒否する。[仕様](../aws-iot-sitewise.md)

AWS を有効にしたネイティブ Rust 版では、`CreateGateway`、`DescribeGateway`、`ListGateways` で IoT SiteWise のゲートウェイ設定を保存・取得・一覧表示できます。`gatewayPlatform` には `greengrass`、`greengrassV2`、`siemensIE` のうち 1 種類だけを指定します。実機への接続、ゲートウェイ機能の設定同期、ゲートウェイ経由のデータ取り込みは行いません。

Amazon MemoryDB は、クラスター、ACL、ユーザー、サブネットグループ、パラメータグループをチームごとの SQLite に保存する。クラスターと ACL の状態は保存せず、読み取り時のエンジン時計から creating、updating、modifying を経て available または active と評価する。アカウントの default ユーザーと変更できない open-access ACL はコードから提供し、保存しない。ノード数の上限、エンジンのアップグレード経路、TLS を無効にしたクラスターは open-access ACL を使う規則は公式文書に従う。クラスターは[ローカルポート](../local-ports.md)で Redis クライアントに応答し、1 つのノードが全スロットを持つクラスターモードで動く。open-access ACL のクラスターはシミュレーターの資格情報、それ以外は IAM 認証トークンでサインインし、どちらも `memorydb:Connect` を求める。ユーザーのアクセス文字列はコマンドごとに評価し、評価できない規則を持つユーザーのサインインは断る。Redis OSS や Valkey のエンジンは動かさず、スナップショット、マルチリージョンクラスター、KMS、SNS 通知は拒否する。[仕様](../aws-memorydb.md)

Amazon Lightsail は、インスタンス、ブロックストレージのディスク、静的 IP と、それらのアタッチをチームごとの SQLite に記録する。仮想マシンは起動しない。作成または開始したインスタンスは `pending` のまま `running` にならず、操作レコードは `Started` のまま理由を示す。停止すると `stopped` になる。テーブルの制約は、ほかの状態と二重のアタッチを受け付けない。起動以外の変更は即座に完了し、`Succeeded` の操作レコードを返す。ブループリントとバンドルは AWS CLI リファレンスの例にある各 3 件に固定する。再起動、ポート、キーペア、スナップショットなど他の操作は HTTP 501 を返す。Issue #104 のうち、ワークロードの実行は満たさない。静的 IP は文書用ブロック 203.0.113.0/24 から払い出し、ルーティングされない。リージョンごとに分離され、起動時に行は書き込まない。[仕様と制限](../aws-lightsail.md)

Amazon ElastiCache は、キャッシュクラスター、レプリケーショングループ、スナップショットの設定とライフサイクルをチームごとの SQLite に保存する。状態（creating、modifying、snapshotting、available）は保存せず、読み取り時のエンジン時計から評価する。スナップショットは取得時点の設定の記録でありデータは持たず、削除時の最終スナップショットは削除と同じトランザクションで保存する。エンジンが redis か valkey のキャッシュは、[ローカルポート](../local-ports.md)で Redis クライアントに応答する。コマンドはシミュレーター自身が上限付きで実装し、キーは同じ SQLite に保存して、リソースの行が消えるとトリガーで消す。複数のコマンドを含む EXEC は 1 つのトランザクションで実行する。Memcached、コピー、エクスポート、リストアは提供しない。[仕様](../aws-elasticache.md)

AWS End User Messaging SMS は、送信者 ID、送信者 ID のプール、設定セット、オプトアウトリストをチームごとの SQLite に保存する。SendTextMessage は AWS が公開している宛先シミュレーター電話番号だけを受け付け、メッセージをリージョンごとのローカルシンクに保存して、受付時の TEXT_QUEUED、1 秒後の TEXT_PENDING、2 秒後のその番号について文書化された結果（Success は TEXT_SUCCESSFUL、Failure は TEXT_UNKNOWN）へと状態を進める。状態は受付時刻とエンジンの時計から導き、保存しない。間隔と TEXT_UNKNOWN はシミュレーターの選択である。設定セットのイベント送信先（ローカルの SNS トピックか、IAM ロールで書き込む CloudWatch Logs のロググループ、最大 5 件）には各状態を 1 回だけ送り、結果を記録に残す。次に送るイベントは受付と同じトランザクションで保存するため、停止しても失われない。通信事業者には何も送信せず、記録とイベントの両方がそのことを示す。メッセージフィードバックを有効にした送信は PutMessageFeedback で RECEIVED か FAILED になり、1 時間設定されなければ読み取り時の評価で FAILED になる。メッセージを返す公式操作は存在しないため、記録はチームのオペレーターだけが `/_simulator/v1/sms/sink/<region>/messages` で参照・削除する。Firehose と EventBridge のデフォルトバスへの送信は行わない。電話番号、音声、MMS、登録、オプトアウト番号など他の操作は HTTP 501 を返す。AccessDeniedException は API リファレンスどおり HTTP 400 とする。リージョンごとに分離され、起動時に行は書き込まない。[AWS End User Messaging SMS](../aws-end-user-messaging-sms.md)

AWS Fault Injection Service は、実験テンプレートから実験を開始・停止する。実行できるアクションは `aws:fis:wait` と `aws:kinesis:stream-provisioned-throughput-exception` の 2 つだけで、後者は解決したローカルの Kinesis データストリームに対する GetRecords・GetShardIterator・PutRecord・PutRecords を、アクションの終了か StopExperiment まで ProvisionedThroughputExceededException にする。実験の状態はバックグラウンド処理を持たず、開始時に保存したスケジュールとエンジンの時計から読み取りのたびに導出する。対象は ARN 指定のストリームのみで、存在しない ARN の実験は InvalidTarget で失敗する。ロールは引き受けず、他のアクション、CloudWatch アラームの停止条件、ログ、レポート、マルチアカウント、セーフティレバーは拒否する。公式クォータ（リージョンあたり実行中 5、テンプレート 500、保持 120 日など）を適用する。[操作と制限](../aws-fis.md)

Amazon DocumentDB は、docdb SDK クライアントが使う RDS API（署名名 rds、API 2014-10-31）を通じ、エンジンが docdb の DB クラスター・DB インスタンス・手動クラスタースナップショットをチームごとの SQLite に保存する。状態はバックグラウンド処理なしで読み取りのたびにエンジン時計で評価し、creating・stopping・starting は 3 秒（シミュレーターの選択）、停止したクラスターは 7 日後に自動で起動する。インスタンスは既存の docdb クラスターに属し、停止中のクラスターは変更・削除・スナップショット取得ができず、削除はインスタンスのない available のクラスターだけで、最終スナップショットは削除と同じトランザクションで保存する。以前のリリースが保存した行はライフサイクルを持たず creating のまま残る。停止しておらず、インスタンスを持つ docdb のクラスターは、TLS の[ローカルポート](../local-ports.md)で MongoDB クライアントに応答する。文書は同じ SQLite に保存し、停止と再起動の後も残り、クラスターと共に消える。サインインは SCRAM で、アクセスキー ID とシークレットを使い、クラスターへの `rds:ModifyDBCluster` を命令ごとに確かめる。SCRAM の値は保存しない。スナップショットは、データベース・文書・索引を、行の保存と同じトランザクションで写し取り、コピーと、新しいクラスターへの復元ができる。元を変えても消しても写しは変わらない。全スナップショットの合計は 4 万件・64 MiB まで。時点を指定する復元は「今」だけを受け付ける。[仕様と制限](../aws-documentdb.md)

Amazon Neptune Database は、neptune SDK クライアントが使う同じ RDS API を通じ、エンジンが neptune の DB クラスターと DB インスタンスを、DocumentDB と同じ状態遷移（時計による評価、停止と開始、7 日後の自動起動、最大 16 インスタンス、手動スナップショットと削除時の最終スナップショット）で保存する。両サービスの公式ガイドが同じ規則を記しているため、実装を分けず、エンジン名だけで区別する。インスタンスは同じエンジンの既存クラスターにだけ属し、作成にはクラスターの ARN に対する `rds:CreateDBInstance` も必要とする。クラスターの `CopyTagsToSnapshot` が true で、要求にタグが無いときは、クラスターのタグをスナップショットへ写す。以前のリリースの行は creating のまま残る。Neptune Database のエンジン、エンドポイント、`neptunedata` のデータ操作は存在せず、グラフの問い合わせは Neptune Analytics の openCypher サブセットだけが動く。[仕様と制限](../aws-neptune.md)

Amazon Lex V2 は、モデル構築 API（lexv2-models）とランタイム API（lexv2-runtime、どちらも署名名 lex）を提供する。インテント、カスタムスロットタイプ、スロットは DRAFT のロケールに保存し、ビルドはその定義のスナップショットを取る（3 秒間 Building の後 Built または Failed）。番号付きバージョンは最後に成功したビルドを複製し、エイリアスは既存のバージョンを指す。RecognizeText はエイリアスが指すバージョンの定義に対して固定の規則で会話を進める。サンプル発話との単語単位の一致でインテントを選び、必須スロットをプロンプトで聞き取り、maxRetries を使い切ると AMAZON.FallbackIntent に移り、すべての必須スロットがそろうと ReadyForFulfillment で終える。機械学習モデル、音声、Lambda 関数は存在せず、Fulfilled を報告することはない。セッションは idleSessionTTLInSeconds で読み取り時に失効する。[仕様と制限](../aws-lex.md)

Amazon MWAA は、環境とその DAG・実行・ログ・XCom をチームごとの SQLite に保存する。公式の値集合（API リファレンスの Airflow バージョン）・スケジューラ数・クォータ（1 リージョン 10 環境、ワーカー 25、Webserver 5。xlarge と 2xlarge の別枠 5 は未実施）を作成と更新で検証する。Apache Airflow 本体は動かさず、S3 の DAG フォルダーの Python を、隔離した CPython の中の小さな互換部品で解釈する。フォルダーを読めた Airflow 2 の環境は AVAILABLE、読めない環境と Airflow 3 の環境は CREATE_FAILED になる。対応しない部品はファイルごとの import エラーにする。ワーカーはチームに 1 つで、タスクを 1 つずつ、実行ロールの権限で動かす。ロールは iam:PassRole を確かめたものだけを使い、信頼はタスクの開始ごとに読み直す。DAG のコードが返す答えは 1 か所で検証してから使い、シミュレーター自身の不具合は、その環境を UNAVAILABLE にするだけにとどめる。InvokeRestApi は Airflow 2.10.3 の REST API のうち DAG・実行・タスク・ログ・XCom・import エラーに答え、ほかの道は RestApiStatusCode 501 とする。CreateCliToken、CreateWebLoginToken、PublishMetrics は 501 とする。[仕様と未検証事項](../aws-mwaa.md)

Amazon Managed Grafana は、ワークスペース、設定文字列、Grafana バージョン、IAM Identity Center のユーザー／グループ ID ごとのロール（ADMIN・EDITOR・VIEWER）をチームごとの SQLite に保存する。公式クォータ（1 リージョン 5 ワークスペース、プレフィックスリストと VPC エンドポイント各 5）と公式の IAM アクション（CreateWorkspace の iam:PassRole と TagResource、ListVersions の DescribeWorkspace を含む）を検証し、バージョンは 9.4・10.4・12.4 の一覧とアップグレードのみを扱う。Grafana サーバーは実行しないため、ワークスペース URL、ダッシュボード、Grafana HTTP API は存在せず、認証・ライセンス・API キー・サービスアカウントの操作は 501 とする。可視化はシミュレーター独自の `GET /_grafana/panel` の 1 経路だけで、ローカルの Managed Service for Prometheus に保存されたサンプルを PromQL のサブセットで評価し、コンソールが折れ線で描く。指定したユーザーのワークスペースロール、`PROMETHEUS` データソース、ワークスペースの IAM ロールの `aps:QueryMetrics`、呼び出し元自身の IAM 許可をすべて求め、パネルは保存しない。[仕様と未検証事項](../aws-managed-grafana.md)

AWS AppFabric は、アプリバンドル、アプリ認可、インジェスチョン、インジェスチョン送信先をリージョンごとの SQLite に保存する。認証情報は検証後に破棄する。アプリケーションには接続せず、オペレーターが `--appfabric-tenants-file` で宣言した合成テナントにだけアプリ認可を接続できる。インジェスチョンの開始は、そのテナントの監査レコードを同じトランザクションでローカルの S3 に raw の JSON として書き、送信先ごとに `Active` か、理由付きの `Failed` を記録する。OAuth2 のコード交換、OCSF、Parquet、Firehose への配信は行わず、ユーザーアクセス確認は 501 で拒否する。子リソースは所有する親の下だけで参照でき、削除は依存先を先に削除した場合に限る。[保存と制限の仕様](../aws-appfabric.md)

AWS Global Accelerator は、AWS と同じく全操作を us-west-2 で署名された要求だけに提供し（他リージョンの要求は拒否する）、無効のままの標準アクセラレーターにリスナーとエンドポイントグループを持たせ、チームごとの SQLite の専用テーブルに保存する。リスナーのポートはアクセラレーター内で重複できず、エンドポイントグループはリスナーとリージョンごとに 1 つ、エンドポイントはグループごとに 10 まで、リスナーはアクセラレーターごとに 10 までとし、依存するリソースが残るリスナーやアクセラレーターは削除できない。エンドポイント ID は形式だけを検証し、名指しされたリソースの存在は確認しない。エンドポイントの HealthState は、ローカルの Application Load Balancer が実際に行ったターゲットのヘルスチェックの結果だけを HEALTHY か UNHEALTHY で返し、それ以外は INITIAL のままにする。ローカルの選択要求（`/_globalaccelerator/route`、AWS の API ではない）は、トラフィックダイヤル、重み、クライアントアフィニティ、フェイルオーバー、ポートオーバーライドの公開された規則から、あるクライアントの接続が選ぶエンドポイントを毎回同じ結果で答える。ハッシュはシミュレーター独自の規則で、クライアントに近いリージョンの順は要求が指定し、アドレスの割り当てと通信の転送は行わない。各操作は状態を読む前に `globalaccelerator:` アクションを評価し、拒否された要求は状態を変えない。[仕様と制限](../aws-global-accelerator.md)

Amazon VPC Lattice は、サービスネットワーク、サービス、リスナー、サービスおよび VPC の関連付け、認証ポリシーをリージョンごとの SQLite に保存する。関連付けは対象が存在するときだけ作成でき、関連付けが残る間はサービスネットワークとサービスを削除できない。ローカルの 1 リクエストは `/_vpc-lattice/{リージョン}/{VPC ID}/{サービスのドメイン名}/{ポート}/{パス}` で受け、VPC の関連付けとサービスの関連付けで解決し、認証タイプが AWS_IAM のときは呼び出し元のアイデンティティポリシー、サービスネットワーク、サービスの順に `vpc-lattice-svcs:Invoke` を評価し、HTTP リスナーの既定アクションに従い、固定レスポンス（404 または 500）を返すか、LAMBDA ターゲットグループに登録したネイティブの Lambda 関数を、関数自身のリソースポリシーが許可するときだけ実行してその応答を返す。評価できない Condition や NotPrincipal などを含むポリシーは保存時に拒否する。Lambda 以外のターゲットへの転送は拒否し、リスナールール、TLS 終端、実ネットワーク、DNS ゾーンは作らず、それらの操作は 501 で拒否する。詳細は [docs/aws-vpc-lattice.md](../aws-vpc-lattice.md) を参照。

AWS を有効にしたネイティブ Rust 版では、`CreateServiceNetwork`、`GetServiceNetwork`、`ListServiceNetworks` で VPC Lattice のサービスネットワーク設定を保存・取得・一覧表示できます。名前はリージョン内で一意とし、上限はリージョンごとに 50 件です。設定を作成してもサービスや VPC の関連付け、リスナーの作成、通信の転送は行いません。

AWS RTB Fabric は、リクエスターゲートウェイ、レスポンダーゲートウェイと、その間のリンクをリージョンごとの SQLite に保存する。リンクは同じリンク ID の行を両方のゲートウェイの下に 1 つずつ持ち（ARN、タグ、属性、ログ設定は片側ずつ）、作成、承認、拒否、削除は両方の行を 1 つのトランザクションで変える。ローカルの入札リクエストは `POST /_rtbfabric/{リージョン}/{リクエスターゲートウェイ ID}/link/{リンク ID}/{パス}` で受け、ACTIVE のリンクだけを通し、レスポンダーゲートウェイのドメイン名がローカルの Application Load Balancer の DNS 名であるときに、そのリスナーの固定レスポンスまたは登録済みの Lambda 関数の応答を返す。公式 API のレスポンダーは Lambda 関数を直接指定できないため、この経路だけを提供する。応答の制限時間は公式の 1.5 秒で、超えると 408、届けられないときは 503 を返す。呼び出しごとの Python インタープリターの起動はシミュレーター側の負荷なので制限時間に含めず、関数がイベントを受け取ってから数える。サービス認可リファレンスに入札リクエストのアクションはないので IAM は評価しない。モジュール、外部リンク、HTTPS とマネージドエンドポイントへの転送は行わない。詳細は [docs/aws-rtb-fabric.md](../aws-rtb-fabric.md) を参照。

AWS PrivateLink は、EC2 の API の一部としてカタログが提供する。VPC エンドポイントサービス、許可されたプリンシパル、インターフェイスエンドポイントをリージョンごとの SQLite に保存する。接続の状態はエンドポイントの行だけが持ち、承認、拒否、接続の一覧は同じ行を読み書きする。サービスの前提はローカルの Network Load Balancer で、対象にできるのは同じ VPC の Application Load Balancer 1 つだけである。サービスが使うロードバランサーと、エンドポイントが使うサブネットとセキュリティグループは、外部キーで削除を防ぐ。ローカルの 1 リクエストは `/_privatelink/{リージョン}/{VPC エンドポイント ID}/{ポート}/{パス}` で受け、`available` のエンドポイントだけを通して、既存のロードバランサーの経路でターゲットに届ける。新しいポートは開かず、ネットワークインターフェイスと DNS は作らない。詳細は [AWS PrivateLink](../aws-privatelink.md) を参照。

AWS Verified Access も EC2 の API の一部としてカタログが提供する。インスタンス、信頼プロバイダー、グループ、エンドポイントと、グループとエンドポイントの Cedar ポリシーをリージョンごとの SQLite に保存する。ポリシーの解析と評価は Verified Permissions と同じ評価器を使う。信頼プロバイダーには接続せず、OIDC のクライアントシークレットは受け取った直後に捨て、保存も返却もしない。エンドポイントは通信を提供しないため `pending` のままで、理由を `Status.Message` で返す。運用者だけが使える `POST /_simulator/v1/verified-access/evaluations` は、リクエストの内容と信頼データを受け取り、保存済みのポリシーによる許可または拒否を返す。何も保存しない。詳細は [AWS Verified Access](../aws-verified-access.md) を参照。

AWS Elemental MediaTailor は、再生設定の読み取り時にシミュレーター自身のオリジン上の HLS エンドポイントプレフィックスを返し、サーバー側 (GET /v1/master) とクライアント側 (POST /v1/session) の広告挿入セッションをチームごとの SQLite に保存する。オリジンのマニフェストは、呼び出し元に s3:GetObject を評価したうえで、同じリージョンのシミュレーター自身の S3 オブジェクトからだけ読み取り、他のホストには接続しない。マニフェストは決定的に書き換え、バリアントをセッションのプレイリストへ、セグメントなどの URI を絶対 URL か CDN のコンテンツプレフィックスへ置き換え、広告マーカーはパススルーが有効な場合を除いて取り除く。シミュレーターは何もトランスコードしないため、広告判定サーバーには要求を送らず、広告もスレートも挿入せず、ブレークには元のコンテンツが残る。セッションは削除された設定や作り直された同名の設定では使えず、最後に配信したメディアプレイリストの長さの 10 倍で期限切れになり、読み取り時に評価して HTTP 400 を返す。DASH とチャネルアセンブリの再生は提供しない。[仕様と制限](../aws-mediatailor.md)

Amazon Managed Service for Apache Flink は、アプリケーション・バージョン・タグを制御プレーンのメタデータとしてチームごとの SQLite に保存する。Flink エンジンは組み込まず、ジョブも実行しないため、アプリケーションは常に READY のままである。StartApplication はランタイム・実行設定・復元元スナップショット・コードの有無を検査し、受け付けた開始をアプリケーション操作として記録して即座に FAILED とし、実行ロールやコードの問題と Flink エンジンがないことを理由として ListApplicationOperations と DescribeApplicationOperation で返す。STARTING や RUNNING にはならない。StopApplication・RollbackApplication・CreateApplicationSnapshot は実行中でないアプリケーションとして拒否し、スナップショットは存在しないものとして答える。アプリケーションコードは作成・更新時に実行ロールで S3 から一度だけ読み、本体は保存せずサイズ・MD5・SHA-256・アーカイブかどうかだけをバージョンごとに保持する。それ以外の ApplicationConfiguration と CloudWatchLoggingOptions は読む処理がないため UnsupportedOperationException で拒否し、UpdateApplication は CurrentApplicationVersionId を要求し、実行ロールの置換とランタイムのインプレースアップグレードを新しいバージョンとして記録する。ランタイムは公式ガイドの「READY のアプリケーションは任意の Flink バージョンへ更新できる」に従い Flink ランタイム間でのみ変更でき、Studio と SQL のアプリケーション、Studio・SQL・提供終了した Flink への変更は拒否する。各バージョンは作成時のランタイムを保持する。SQL-1_0 と FLINK-1_6/1_8/1_11 は AWS が新規作成を終了した日付（2025-10-15、2024-11-05）を根拠に拒否し、SQL アプリケーションへのバージョン操作も公式モデルどおり拒否する。DeleteApplication は SDK が秒単位で送る CreateTimestamp との一致を要求し、バージョンとタグをまとめて削除する。1 アプリケーションのタグは公式どおり 50 まで、1 リージョン 100 アプリケーションは公式 quota 記載どおりの上限、1 アプリケーション 1000 バージョンは公式に記載がないシミュレーター独自の上限で、公式 quota や状態遷移表で確認できなかった点は docs/aws-managed-flink.md に列挙している。有限モデル ManagedFlinkApplications は拒否時の無変更・リージョン分離・古いバージョンの拒否・バージョン番号の連続・削除時の整合・アップグレードでランタイムの種別が変わらず過去バージョンのランタイムが書き換わらないことを検査するが、実装の証明ではない。
AWS Cloud WAN は Network Manager API のコアネットワーク、ポリシーバージョン、変更セット、VPC アタッチメントをチームごとの SQLite の専用テーブルに保存する。ポリシー文書は公式のパラメーター仕様に沿って同期的に検証し、拒否した文書は CoreNetworkPolicyException でパスとともに返す（エラーコードはシミュレーターの選択）。ネットワーク関数グループ、ルーティングポリシー、アタッチメントのルーティングポリシールールは拒否する。バージョン番号は再利用せず、実行は自動では起こらず、LIVE は常に 1 つで、使用中のエッジロケーションやセグメントを取り除くバージョンの実行と LIVE の削除は拒否する。アタッチメントはシミュレーター自身の EC2 の VPC とサブネットだけを受け付け、作成時に attachment-policies でセグメントへ割り当て、受け入れが必要なセグメントでは承認か拒否を待つ。GetNetworkRoutes は読み取り時に LIVE ポリシーと AVAILABLE なアタッチメントから経路を計算し、パケットは転送せず BGP も動かない。グローバルネットワークあたり 1 コアネットワーク、VPC あたり 5 アタッチメントなど公開されたクォータを適用する。各操作は状態を読む前に `networkmanager:` アクションを評価し、拒否された要求は状態を変えない。Connect や VPN などその他のアタッチメントは HTTP 501 を返す。[仕様と制限](../aws-cloud-wan.md)


Amazon CodeGuru Profiler は、プロファイリンググループに加えてエージェントのデータ経路を提供する。ConfigureAgent はグループの profilingEnabled から shouldProfile を返す。PostAgentProfile は AWS の Python エージェントが送る JSON プロファイルを受け取り、受信時刻の UTC 5 分バケットごとの集約としてチームごとの SQLite に保存する。ListProfileTimes と GetProfile は、5 分・1 時間・1 日の集約を読み取り時に計算する。保持期間（15 日・60 日・3 年、GetProfile API リファレンス記載）は、読み取りのたびにエンジンの時計で評価する。profileToken は 24 時間、同じ本文の再送を一度だけ保存する。Ion 形式、gzip、未知のメンバー、上限超過は ValidationException で拒否し、何も保存しない。推奨事項・異常検知・検出結果、通知チャネル、リソースポリシーは HTTP 501 で拒否する。CodeGuru Security は 2025 年 11 月 20 日に提供を終了したため、提供しない。

Amazon CodeGuru Reviewer は、ローカルの CodeCommit リポジトリの既存の関連付けと、ブランチのリポジトリ分析を提供する。AWS は 2025 年 11 月 7 日以降、新しい関連付けを作らせないため、AssociateRepository は HTTP 501 で拒否し、既存の関連付けはシミュレーターの運用者が供給する。分析はリクエストのトランザクション内で終わり、シミュレーター独自の行単位の規則だけを使う。規則 ID は tenkacloud-simulator/ で始まり、Amazon CodeGuru の検出器を模倣しない。1 回の分析は 100 ファイル、1 MiB、推奨事項 100 件までで、超えるとレビューは Failed になり、推奨事項を保存しない。

AWS Directory Service は、AWS Managed Microsoft AD のディレクトリ、ローカルのディレクトリ間の信頼関係、AWS Directory Service Data のユーザー、グループ、メンバーシップを記録する。ドメインコントローラーは動かず、LDAP、Kerberos、DNS、SMB は提供しない。この制限は StageReason にも示す。作成時に 2 つのサブネットをネイティブ EC2 と同じトランザクションで確認する。VerifyTrust は、リモートドメインのディレクトリがシミュレーター内にあり、方向が対になり、種別と信頼パスワードが一致するときだけ Verified とする。これは 2 つの記録を比べるシミュレーター独自の判定である。信頼パスワードはソルト付き PBKDF2-HMAC-SHA256 のダイジェストだけを保存し、管理者とユーザーのパスワードは検査後に破棄する。ディレクトリの下にある記録はすべてディレクトリの ARN を接頭辞に持ち、DeleteDirectory が 1 文で削除する。別サービスが所有する親を持つリソースは、共通エンジンの ParentService と Preflight で表す。詳細は [AWS Directory Service](../aws-directory-service.md) に記す。

AWS IoT TwinMaker は、ワークスペースとシーンに加えて、コンポーネントタイプとエンティティを、チームごとの SQLite にリージョンとワークスペース別に保存する。コンポーネントタイプは静的なプロパティ定義だけを持ち、extendsFrom で最大 10 の親から定義を継承する。isStoredExternally のプロパティを持つ型は、ユーザーガイドの記述どおり抽象型となり、エンティティには追加できない。エンティティは親子の木構造をとり、各コンポーネントのプロパティ値を、データ型、allowedValues、必須指定、シングルトン指定、リレーションシップの参照先に照らして保存前に検証する。コンポーネントタイプの更新・削除は、既存のエンティティを無効にする場合に拒否する。GetPropertyValue は、エンティティとコンポーネントを指定した問い合わせに、保存値、なければ既定値で答える。クォータはエンドポイントとクォータのページの既定値に従う。データコネクター、時系列プロパティ、複合コンポーネント、プロパティグループ、パラメーター式は ValidationException で拒否する。BatchPutPropertyValues、GetPropertyValueHistory、ExecuteQuery、同期ジョブ、メタデータ転送ジョブ、料金プランは HTTP 501 で拒否する。
[AWS Network Firewall](../aws-network-firewall.md) のファイアウォールは、VPC ファイアウォールだけを対象にカタログの行としてチームの SQLite に保存し、ファイアウォールポリシー、サブネットの対応付け、削除・サブネット変更・ポリシー変更の各保護、楽観的ロック用の UpdateToken を扱う。保護は API リファレンスどおり省略時に TRUE とし、保護中の削除や変更は InvalidOperationException で拒否する。ファイアウォールはリージョンごとに文書化された上限の 5 まで、使用中のポリシーは削除できず、ポリシーの NumberOfAssociations は読み取り時に数える。シミュレーターが保持するサブネットへの対応付けごとにファイアウォールエンドポイント（`vpce-`）を置き、全サブネットにエンドポイントがあってポリシーを評価できるときだけ DescribeFirewall が READY を返す。ポリシーを適用する通信経路は一つで、インターネットからインターネット向けロードバランサーへのリクエスト（`/_elb/`）である。インターネットゲートウェイに関連付けたルートテーブルとロードバランサーのサブネットのルートテーブルを往復とも読み、同じエンドポイントを通るときだけ、データベーストランザクションの外で既存の評価器に判定させる。DROP は待たずに 504、REJECT は 502、非対称な経路と評価できないポリシーは 501 とし、リスナーには届けない。エンドポイント宛てのルートがない VPC の挙動は変わらない。アラートは、設定した CloudWatch Logs のロググループにだけ書く。クライアントのアドレスを持たない PrivateLink、VPC Lattice、内部ロードバランサー、ゲストの通信は対象外である。このほか `GET /_network-firewall/evaluate` が、送信元・宛先・プロトコルと HTTP ホスト名または TLS SNI で指定した 1 接続について、保存済みポリシーの判定（PASS、DROP、REJECT、ALERT）と決め手のルールを、文書化された評価順序で計算して返す。対応する文法の外にあるルールは読み飛ばさず「評価しない」と拒否する。このパスは答えるだけで、通信を止めず、状態も変えない。Global Accelerator の経路選択と同じく、サービス定義の `Questions` に宣言した読み取り専用のパスを共通の処理が受け付ける。トランジットゲートウェイ接続、エンドポイントの関連付け、分析、フロー操作は HTTP 501 で、ALERT と CloudWatch Logs 以外のログ設定は InvalidRequestException で拒否する。各操作は状態を読む前に `network-firewall:` アクションを評価し、拒否された要求は状態を変えない。

Amazon WorkSpaces Secure Browser は、ポータル・ユーザー設定・ネットワーク設定・ブラウザー設定・IP アクセス設定を制御プレーンのメタデータとしてチームごとの SQLite に保存する。ブラウザーセッション・ストリーミングインスタンス・VPC 内のネットワークインターフェイス・IAM Identity Center アプリケーションは作らず、ポータルは常に Incomplete のままで、セッション系操作は HTTP 501 を返す。AssociateUserSettings・AssociateNetworkSettings はポータルと設定の双方に関連を 1 トランザクションで記録し、1 つの設定を複数ポータルで共有できる。ポータルが別の設定を持つ状態での関連付け、関連中の設定の削除は ConflictException で拒否し、設定のないポータルの解除は ResourceNotFoundException を返す（AWS の挙動は API リファレンスに記載がなく未確認）。DeletePortal は同じトランザクションで設定側の関連を解除する。認可はサービス認可リファレンスどおり、関連付けではポータルと設定の両 ARN、解除ではポータル ARN だけを読み取り前に評価し、タグ付き作成では TagResource も評価する。ネットワーク設定は書き込みトランザクション内でネイティブ EC2 の VPC・サブネット（2 つ以上のアベイラビリティーゾーン）・セキュリティグループと照合するが、その後の EC2 側の削除は追跡しない。カスタマー管理キーは暗号化しないため拒否し、ユーザー設定・ネットワーク設定の更新トークンは作成トークンと同じ 24 時間で照合と削除を行う。有限モデル SecureBrowserAssociations は拒否時の無変更・双方向の関連の一致・使用中の設定の削除拒否・ポータル削除時の解放・リージョン分離を検査するが、実装の証明ではない。詳細は [docs/aws-workspaces-web.md](../aws-workspaces-web.md)。


Amazon Quick Sight は、既存の汎用フォルダー・名前空間に加えて、データソース・データセット・SPICE インジェスト・グループ・分析・ダッシュボード（バージョンと公開バージョン）・ダッシュボード権限をチームごとの SQLite の専用テーブルでネイティブに扱う。データソースは Type S3 のマニフェスト位置だけを受け付け、データセットは STRING 列の S3Source 表 1 つを SPICE に取り込む。インジェストはリクエスト内で同じ Region のネイティブ S3 からマニフェストと CSV/TSV ファイルを読み、呼び出し元の s3:GetObject を評価したうえで、列数が合う行を数えて COMPLETED または FAILED（公式の ErrorInfo 種別）を記録する。行の値は保持せず、可視化やクエリは実行しない。分析とダッシュボードは Definition を公式シェイプで検証し、宣言したデータセットの存在、quicksight:PassDataSet、DataSetIdentifier と ColumnName の参照を確認して保存する。UpdateDashboard は新しいバージョンを公開せずに追加し、UpdateDashboardPublishedVersion で公開する。ダッシュボードは default 名前空間のグループにだけ共有でき、SearchDashboards は保存された付与から結果を返す。手動更新の 24 時間 32 回、名前空間あたり 10,000 グループ、列数・列名・フィールド長は公式記載の上限、その他の上限（1 リージョン 100 件、16 ファイル・1 MiB など）はシミュレーター独自の選択で、確認できなかった公式規則（閲覧者・所有者のアクション一覧など）は docs/aws-quicksight.md に列挙している。Rust 版も既存の47操作を登録し、ローカルS3の読み取りと保存を1つのトランザクションで行うため、更新が競合で失われる経路は発生しない。有限モデル QuickSightSharing は拒否時の無変更・既存グループへの付与・検索と付与の一致・公開バージョンの存在・失敗インジェストの行数保持・読み取り後に変わったソースの取り込み拒否を検査するが、実装の証明ではない。

AWS Data Pipeline は、Default・S3DataNode 二つ・CopyActivity 一つだけの定義を検証し、有効化するとローカル S3 の一つのテキストオブジェクトを同じ Region の別キーへコピーする。パイプライン、定義、実行履歴はチームごとの SQLite に保存し、プロセスの外へは何も送らない。コピーは有効化の 2 秒後に、そのパイプラインを読む最初の操作がエンジンの時計で評価して SQLite の同一トランザクションで実行し、バックグラウンドの処理は持たない。実行はパイプラインのロール（datapipeline.amazonaws.com を信頼するネイティブ IAM ロール）自身の s3:GetObject と s3:PutObject の許可で行い、権限・ロール・入力・Region・容量のどれかが満たされない実行は出力を変えずに FAILED となる。定義の保存と有効化では、呼び出し主体が定義の role に対して iam:PassRole を持つことを書き込みの前に確認する（Developer Guide に基づくこのシミュレーターの解釈）。コピーが拒否された実行は SQLite のセーブポイントを巻き戻し、出力オブジェクトを一切変えない。タスクランナー、EC2/EMR、スケジュール、パラメーター、タグは InvalidRequestException または検証エラーで拒否し、公式のその他の操作は HTTP 501 UnknownOperationException で拒否する。

AWS AppSync は、GraphQL API・スキーマ・データソース・リゾルバーをチームごとの SQLite に保存し、シミュレーター自身のポートの `POST /_appsync/{region}/{apiId}/graphql` でクエリとミューテーションに答える。StartSchemaCreation は GraphQL のスキーマ定義言語をその場で構文解析し、未定義の型、ユーザー定義スカラー、入力型と出力型の取り違え、Query ルートの欠落などを FAILED と行番号つきの詳細で返す。失敗した試行は受理済みの定義とリゾルバーを変えない。リゾルバーは受理済みスキーマのオブジェクト型のフィールドと既存のデータソースにだけ UNIT として作成でき、PIPELINE、関数、型操作、EvaluateCode と EvaluateMappingTemplate は BadRequestException または HTTP 501 UnknownOperationException で拒否する。マッピングテンプレートとコードは保存して返すだけで評価しない。クエリで動くのは、テンプレートもコードも持たないダイレクト Lambda リゾルバーだけである。関数は、データソースのサービスロールが appsync.amazonaws.com を信頼し lambda:InvokeFunction を許すときに、既存のローカル Lambda の実行系で動く。VTL、APPSYNC_JS、ほかのデータソース、バッチ、キャッシュ、サブスクリプション、イントロスペクションに届くリクエストは、関数を一つも動かす前に HTTP 501 で理由を示して拒否し、結果を作り出すことはしない。認可は、x-api-key ヘッダーがあれば API_KEY(API ごとの有効期限つきキー)、なければシミュレーターの ID による AWS_IAM(ルートフィールドごとの appsync:GraphQL)で判定し、ほかの認可モードは提供しない。GraphQL の構文解析、検証、実行は外部依存のない Go のコードであり、フィールド数と応答の大きさに上限を持つ。スキーマとリゾルバーの操作は公式の service authorization reference に従い各操作の一つのアクションをリソース * で認可し、認可は API の存在確認より前に行う。API を削除するとスキーマ、リゾルバー、データソース、API キーも同じトランザクションで消える。

AWS Transfer Family は、保存済みサーバーの下にサービスマネージドユーザー（SSH 公開鍵・タグ・ロール・セッションポリシー・ホームディレクトリのマッピング・POSIX プロファイル）とディレクトリグループのアクセスを、チームごとの SQLite にカタログ行として保存する。プロトコルが SFTP だけで、PUBLIC、SERVICE_MANAGED、S3 のサーバーは、[ローカルポート](../local-ports.md)で SFTP クライアントに応答する。登録済みの SSH 公開鍵だけでサインインでき、サーバーごとの Ed25519 のホスト鍵は同じ SQLite に保存して、サーバーの行と共に消す。ファイルは CLOSE のときに 1 つのトランザクションで S3 のオブジェクトとして書き、ロールの権限と信頼、セッションポリシー、ホームディレクトリのマッピングを要求ごとに評価する。評価できないポリシーを持つユーザーの操作は断る。FTPS・FTP・AS2 や、VPC、EFS、ディレクトリ認証のサーバーは OFFLINE のままで、ポートを開かない。StartFileTransfer・ListFileTransferResults・TestIdentityProvider とホストキー・証明書・アグリーメント・Web アプリの操作は HTTP 501 の UnknownOperationException を返し、秘密鍵は受け付けない。ディレクトリグループのアクセスと、SID、POSIX プロファイルは保存して返すだけで、評価も解決もしない。ユーザーは IdentityProviderType が SERVICE_MANAGED のサーバーにだけ作成でき（公式モデルの記述）、アクセスは AWS_DIRECTORY_SERVICE のサーバーにだけ作成できる（公式に明記がないシミュレーターの解釈）。SSH 公開鍵は ssh-rsa・ssh-ed25519・ecdsa-sha2-nistp256/384/521 の整形式だけを受け付け、同じ鍵の再登録は ResourceExistsException になる。上限は公式 quota ページのとおり 1 サーバー 10,000 ユーザー、1 ユーザー 50 鍵、1 サーバー 100 アクセスで、書き込みトランザクションの中で数える。ホームディレクトリのマッピングは公式 quota の 2,000 ではなく、リクエストの 4,096 ノード上限に収まるシミュレーター独自の 1 ユーザー・1 アクセスあたり 1,000 件に制限する。DeleteServer はユーザーガイドの記述どおり配下のユーザーを（アクセスも）削除する。認可は service authorization reference のとおり、CreateUser・ListUsers とアクセス操作はサーバー ARN（UpdateAccess は *）、その他のユーザー操作はユーザー ARN で行い、Role を渡す操作は iam:PassRole、タグ付きの CreateUser は transfer:TagResource も確認する。行を読む前に認可し、書き込みは対象行をトランザクション内で読み直す。AccessDeniedException は公式 API リファレンスに合わせ、モデルに定義のある CreateServer・UpdateServer・DeleteServer・CreateWorkflow・DeleteWorkflow では HTTP 400、それ以外では 403 を返す。公式で確認できなかった点は docs/aws-transfer-family.md に列挙している。有限モデル TransferServerPrincipals は拒否時の無変更・リージョン分離・ユーザー数の一致・上限・サーバー削除時の連鎖削除を検査するが、実装の証明ではない。

Amazon DevOps Guru は、Region ごとのリソースコレクション（CloudFormation スタック名、または一つのタグキーとその値のどちらか一方）をチームごとの SQLite に保存し、インサイト・推奨事項・イベントの一覧、検索、参照、削除とフィードバックを提供する。インサイトは AWS の機械学習分析の結果であり作成する API が無いため、シミュレーターは分析を行わず、運用者が --devopsguru-insights-file で指定した合成データだけを起動時に公式シェイプで全体検証して読み込む。インサイトの状態（ONGOING/CLOSED）と可視性はエンジンの時計で読み取り時に評価し、バックグラウンド処理は持たない。削除したインサイト ID とフィードバックは Region ごとに保存し、再起動後も保たれる。公式の終了告知に従い、ファイル無しで起動したプロセスでは 2026-10-29 以降に新規のリソースコレクション追加を拒否し、2027-10-01 以降はすべての操作を ValidationException で拒否する。異常検知、ヘルス、通知、コスト見積もり、組織向け操作は HTTP 501 UnknownOperationException で拒否する。

AWS DevOps Agent（現在の名前は AWS Ops Agent）は、agent space、アセット、トリガー、バックログのタスクをカタログの共有テーブルの行として保存する。アセットの版、ファイル、ファイルの内容は専用の 3 つのテーブルに持ち、内容は指紋ごとに 1 つだけ置く。アセットまたは agent space を消すと、同じトランザクションで一緒に消える。アップロードされたファイルと zip は、大きさ、件数、パス、リンクを展開の前に確かめ、メモリの中でだけ展開する。実行も、ディスクへの展開もしない。トリガーは Inactive のまま起動しない。目標と推奨事項の一覧は空である。チャット、連携、Webhook、承認などの操作は HTTP 501 UnknownOperationException で拒否する。

調査タスクの説明に `Investigate ` に続けてローカルの CloudWatch アラーム ARN を指定した場合、その直前に完了した UTC の 1 分間を調べる。CloudWatch がアラーム評価に使う集計と比較の処理を共用し、アラームの更新や通知を行わずに、根拠となる測定値と判定を記録する。測定値がない場合はデータ不足を明示する。タスクと調査記録を 1 トランザクションで保存し、agent space の削除時に外部キーで一緒に消す。タスク作成時と記録の取得時には、agent space に対する権限に加え、対象アラームの参照権限を毎回確認する。調査結果は後のしきい値変更や測定値追加で書き換わらない。ローカル調査は同期的に完了し、その他のタスクは PENDING_START のまま取り消しを待つ。外部エージェントや推論は使わない。[仕様と制限](../aws-devops-agent.md)

AWS Security Agent は、アプリケーション、agent space、メンバーシップ、セキュリティ要件のパックと要件、資料を、カタログの共有テーブルの行として保存する。資料の内容は専用のテーブルに持ち、資料と一緒に消える。要件の一括操作は、正しくない項目だけを `errors` に返して残りを反映し、上限を超える要求は全体を断る。資料は大きさ、名前、文字コードを確かめて保存するだけで、開かず、実行しない。検査をするエージェントは存在しないので、ペネトレーションテスト、コードレビュー、脅威モデル、所見、対象ドメインの操作は HTTP 501 UnknownOperationException で拒否し、検査の状態を返さない。ロールを受け取る操作は iam:PassRole を確かめる。[仕様と未確認事項](../aws-security-agent.md)


[Amazon AI Operations](../aws-ai-operations.md)（CloudWatch investigations）は、Region ごとに 1 つの調査グループと、そのリソースポリシー・タグをカタログ宣言（`internal/aws/catalog/services_ops2.go`）として保存する。作成と、ロールを送る更新には、そのロールへの `iam:PassRole` を求める。調査を始める操作は公開 API にないため、調査・イベント・報告は存在しない。テレメトリーの走査もモデルの呼び出しも行わない。

Amazon Elastic File System は、ファイルシステムとアクセスポイントを共有カタログの SQLite に、マウントターゲットを専用テーブルに保存する。マウントターゲットはネイティブ EC2 のサブネットとセキュリティグループを書き込みと同じトランザクションで確認し、アベイラビリティーゾーンごとに一つ、ファイルシステムごとに一つの VPC、サブネット内で重複しない IPv4 アドレスという配置規則を守る。状態遷移は即時に完了する。NFS サーバーは存在せず、マウントはできない。ファイルの内容は同じ SQLite に小さな上限付きで保存し、AWS にはないシミュレーターの操作 `/_efs/{マウントターゲット ID}/{アクセスポイント ID}/{パス}` だけで読み、書き、一覧、削除する。この経路はアクセスポイントのルートディレクトリと POSIX ユーザー、モードビットを適用し、呼び出し元の ID ポリシーとファイルシステムポリシーで `ClientMount`、`ClientWrite`、`ClientRootAccess` を判定する。`SizeInBytes` は保存中のファイルから計算する。レプリケーション、ライフサイクル設定、バックアップポリシー、非推奨のタグ操作は HTTP 501 UnknownOperationException で拒否する。[仕様と未確認事項](../aws-efs.md)

AWS Database Migration Service は、レプリケーションインスタンス、Amazon S3 のソース・ターゲットエンドポイント、フルロードのレプリケーションタスクと DMS Serverless のレプリケーション設定をサービス専用の SQLite テーブルに保存する。タスクまたはサーバーレスレプリケーションを開始すると、ソースエンドポイントの ExternalTableDefinition が定義するテーブルのうち選択ルールに一致するものについて、ローカル S3 の <BucketFolder>/<TablePath> 直下の CSV を列型で検証し、ターゲットの <BucketFolder>/<schema>/<table>/LOAD00000001.csv へ書き込む。読み書きは各エンドポイントのサービスアクセスロール（dms.amazonaws.com を信頼するネイティブ IAM ロール）の s3:ListBucket・s3:GetObject・s3:PutObject の許可だけで行い、フルロードはリクエストのトランザクション内でテーブルごとのセーブポイントにより実行するため、失敗したテーブルはターゲットを変えずに Table error として記録される。テーブルごとのチェックポイントは再起動後も残り、resume-processing は完了済みのテーブルを読み直さない。エンドポイントの作成と変更ではサービスアクセスロールへの iam:PassRole を書き込みの前に確認する。S3 以外のエンジン、変更データキャプチャ、タスク設定、タグ、接続テストは ValidationException または HTTP 501 UnknownOperationException で拒否し、実行中の状態は存在しないため停止操作は InvalidResourceStateFault となる。

AWS Storage Gateway は、シミュレーター自身のローカルアプライアンスでゲートウェイを動かす。`GET /_simulator/v1/storagegateway/activation?activationRegion=<Region>`（AWS API ではなく、認証済みのローカル ID が必要）はゲートウェイ VM と同じく activationKey をクエリに持つリダイレクトを返し、そのキーは発行した Region でだけ一度使え、未使用のまま 30 分で失効する（ユーザーガイドの記載）。ActivateGateway でゲートウェイを作ると、127.0.0.1 のネットワークインターフェースと 150 GiB のローカルディスク二つを報告し、AddCache でキャッシュを割り当てた後にテープ（VTL）とキャッシュ型 iSCSI ボリューム（CACHED）を、FILE_S3 では NFS ファイル共有を作成・参照・削除できる。テープサイズ、テープ数、ボリューム数、ファイル共有数はエンドポイントとクォータのページの値で制限し、バーコードは削除後も Region 内で再利用しない。状態はチームごとの SQLite に保存して再起動後も残り、Region ごとに分離する。認可はサービス認可リファレンスに従い、タグ付き作成では AddTagsToResource、CreateNFSFileShare では iam:PassRole も確認する。稼働中のファイルゲートウェイの NFS ファイル共有は、[ローカルポート](../local-ports.md)で NFSv3 クライアントに応答し、ファイルを共有のロールの権限で同じ SQLite の S3 に読み書きする。NFSv3 にはサインインがないため、共有の作成時に `Path` へ加える 128 ビットの乱数と、MAC 付きのファイルハンドルで接続を限る。iSCSI とテープのプロトコルは提供せず、ボリュームとテープはデータを持たない。その他の公式操作は HTTP 501 UnknownOperationException で拒否する。

Amazon Redshift Data API は、redshift モデルのプロビジョニング済みクラスターと、redshift-serverless モデルのワークグループに対して ExecuteStatement、DescribeStatement、GetStatementResult、CancelStatement、ListStatements を提供する。SQL エンジンは持たず、シミュレーター自身が「int4 範囲の整数リテラルを AS 別名付きで並べた SELECT」だけを評価し、それ以外の SQL・Secrets Manager・パラメーター・セッション・CSV 結果は何も保存せずに ValidationException で拒否する。ステートメントは送信時に完了し、データベース名とユーザーがクラスターの DBName と MasterUsername に一致すれば FINISHED（1 行の結果を保存）、一致しなければ FAILED となる。ワークグループでは呼び出し元の IAM ID として接続するため、データベース名だけを名前空間の dbName と比べる。別名が Amazon Redshift の予約語なら FAILED（シミュレーターのメッセージ syntax error at or near）とし、Data API ドキュメントが挙げる rg.* と ra3.* 以外のノードタイプのクラスターでは ValidationException で拒否する。Region ごとに保存するステートメントの文・名前・結果・エラーは合計 32 MiB まで（シミュレーターの選択）とする。結果の列メタデータは Data API ドキュメントの SELECT 1 の例に従う。ステートメントは実行した主体と Region だけが参照でき、24 時間の保持期間と 8 時間のクライアントトークンは公式の値で、読み取り時にエンジンの時計で評価する。クラスターは作成応答では creating、ClusterCreateTime から 1 秒後の読み取りから available と報告する（シミュレーターの選択。以前のリリースが保存した creating の行も同じく読み替え、行は書き換えない）。認可は redshift-data:ExecuteStatement（クラスター ARN）と redshift:GetClusterCredentials（dbuser ARN）、ワークグループでは redshift-data:ExecuteStatement と redshift-serverless:GetCredentials（ワークグループ ARN）を、ステートメントの読み書きより前に確認する。Redshift Serverless の名前空間とワークグループは保存した設定であり、エンドポイントは待ち受けず、管理者パスワードは受け付けない。[Redshift Serverless の仕様](../aws-redshift-serverless.md)、[Redshift Data API の仕様](../aws-redshift-data.md)

Amazon DataZone は、既存のドメインとプロジェクトに加えて、カスタムアセットタイプ、アセットとそのリビジョン、リスティング、サブスクリプションリクエスト、サブスクリプションを専用テーブルに保存する。プロジェクトの所有者は CreateProject を呼び出したプリンシパルで、旧リリースが保存したプロジェクトはチーム管理者が所有する。IAM は各操作の datazone:<操作名> を * に対して最初に評価し、その後、公開側プロジェクトの所有者だけが公開、承認、却下、取り消しを、購読側プロジェクトの所有者だけがリクエストと取り下げを行える。両方のプロジェクトを所有するリクエスト者は即時に承認される。承認されたサブスクリプションはレコードにすぎず、データストアや権限は一切作成しない。フォームタイプ、用語集、データソース、環境、データプロダクト、サブスクリプショングラントは HTTP 501 UnknownOperationException で拒否する。[仕様と未確認事項](../aws-datazone.md)

Amazon Application Recovery Controller は、制御プレーン（クラスター、コントロールパネル、ルーティングコントロール、セーフティルール）とデータプレーン（ルーティングコントロール状態の取得と更新）を、チームごとの SQLite の専用テーブルで提供する。状態の更新は、アサーションルールとゲーティングルール、待機時間、上書き指定を評価した後に 1 つのトランザクションで適用し、拒否された要求は何も変更しない。待機時間は要求時にエンジンの時計で評価し、バックグラウンド処理を持たない。ゾーンシフトは、ネイティブの Application Load Balancer ごとに 1 件だけ有効な、期限付きの状態として記録する。期限は要求時にエンジンの時計で評価し、ロードバランサーを削除すると一緒に消える。可用性ゾーン単位のトラフィックがないため、通信は移動しない。[仕様と制限](../aws-arc.md)

AWS Telco Network Builder は、関数パッケージとネットワークパッケージの CSAR アーカイブを受け取り、tnb_simple_yaml_1_0 の VNFD と NSD を検証してオンボードし、アーカイブと記述子をチームごとの SQLite の専用テーブルに保存する。有効化、使用状態、削除の条件と、リージョンごとの文書化されたクォータは 1 つのトランザクションで評価し、拒否された要求は何も変更しない。ネットワークインスタンスは NOT_INSTANTIATED の記録として作成と削除だけを行う。EKS、VPC、Helm を実際に構築しないため、インスタンス化、更新、終了の要求は、その理由を持つ FAILED のネットワーク操作として記録し、インスタンスの状態を変えない。[仕様と制限](../aws-tnb.md)

AWS HealthOmics は、リファレンスゲノムのインポートジョブで、シミュレーター自身の S3 ストアにある FASTA ファイルを、omics.amazonaws.com を信頼するローカル IAM ロールの権限で読み取り、検証してリファレンスとして保存する。ファイルのバイト列と、そこから計算した FASTA インデックス（.fai）はチームごとの SQLite の専用テーブルに置き、ジョブは開始したリクエストの中で完了するため、バックグラウンド処理を持たない。リファレンスストアは 1 リージョンに 1 つ、リファレンスは 1 ストアあたり 50 までという文書化されたクォータと、リファレンスを含むストアは削除できないという規則を書き込みトランザクションの中で評価する。リードセットも同じロールの境界で gzip 圧縮の FASTQ を読み取る。展開量に上限を設け、書き込みトランザクションの外で全レコードを検査してリード数・塩基数・ETag を求め、ジョブとリードセットを 1 つのトランザクションで保存する。エクスポートはジョブのロールの s3:PutObject でローカル S3 に書き戻す。ワークフローは定義アーカイブのファイル一覧から主定義とエンジンを判定し、パラメータテンプレートとともに保存する。WDL・Nextflow・CWL のエンジンがないため、実行は開始時に理由付きの FAILED として保存し、成功や途中の状態を主張しない。BAM・CRAM は検証エラー、新規顧客に提供されていないバリアントストアは HTTP 501 で拒否する。[仕様と制限](../aws-omics.md)

AWS Security Incident Response は、メンバーシップに加えて自己管理ケースだけを、チームごとの SQLite にリージョン別に保存する。AWS 対応者が必要な `resolverType` が `AWS` のケース、コメント、添付、変更履歴は扱わず 501 または検証エラーで拒否する。状態遷移は UpdateCaseStatus のリファレンスにある自己管理用の表に従い(終了は CloseCase のみ)、終了したケースは読み取り専用で残る。アクティブなケースの上限は 100 件で、認可は実在するケース ARN に対して行う。[仕様と未確認事項](../aws-security-incident-response.md)

Amazon Security Lake は、リージョンごとのデータレイク、AWS ログソース、カスタムログソース、サブスクライバーとタグを、チームごとの SQLite の専用テーブルに保存する。収集するソースは CLOUD_TRAIL_MGMT のバージョン 2.0 だけで、シミュレーターが記録した CloudTrail イベントを 1 つのワーカーが OCSF 1.1.0 の API Activity(Parquet ではなく JSON Lines)に変換し、データレイクの S3 バケットに書き込む。収集の位置、オブジェクト、SQS 通知は同じトランザクションで進めるため、状態 COLLECTING は書き込めたことを示す。S3 アクセスのサブスクライバーには外部 ID を条件とする IAM ロールを作り、購読したソースのプレフィックスだけを許可する。強制するのは既存の STS・IAM・S3 で、Security Lake に別の認可経路は持たない。Glue、Lake Formation の許可、RAM 共有は作成せず、Athena と Lake Formation からはレコードを読めない。CreateDataLake と UpdateDataLake はリファレンスどおりリージョン単位の upsert で、DeleteDataLake は既存の設定(ソースとサブスクライバー)を残す。カスタムソースはアカウントあたり 50 件、サブスクライバーのソースは 10 件まで(ユーザーガイドのクォータ)。認可はサービス認可リファレンスの action とリソースに従い、ロールを渡す操作では iam:PassRole も確認する。HTTPS への通知は拒否し、組織関連の操作は 501。[仕様と制限](../aws-security-lake.md)

[AWS X-Ray](../aws-xray.md) は、セグメントドキュメントをリージョンごとにチームの SQLite へ保存し、同じリクエスト内の文書を1件ずつ検証する。拒否した文書は何も保存せず、上限を超える書き込みは古いトレースを削除せずに拒否する。トレース ID の時刻から30日を過ぎたトレースは返さない。サンプリングルールは設定として保存するだけで、サンプリングの判定、サービスマップ、インサイトは実装しない。

[AWS Systems Manager Incident Manager](../aws-incident-manager.md) は、レプリケーションセット、インシデントレコード、タイムラインイベント、関連アイテムをチームの SQLite に保存する。レプリケーションセットが存在しない間、StartIncident は何も保存せずに拒否する。インシデントは対応計画のテンプレートから作り、テンプレートの dedupeString が OPEN のインシデントと同じなら新しいインシデントを作らず既存の ARN を返す。時刻はすべてエンジンの時計から付け、RESOLVED のインシデントは再開しない。呼び出し元のほか、EventBridge のルールと CloudWatch のアラームも、対応計画を対象にしてインシデントを開始できる。どれも StartIncident と同じ処理を通り、`ssm-incidents:StartIncident` を評価する。連絡先とエスカレーションプランは `ssm-contacts` としてリージョンごとに保存し、対応計画に書かれた連絡先への呼び出しを段階ごとに進める。ページ、有効化コード、SNS への発行の結果は、チームの運営者だけが読むローカルの入口に残す。SMS、音声、メールは送らず、送った時刻も返さない。更新は、トピックポリシーが `ssm-incidents.amazonaws.com` に許すローカルの SNS トピックへ発行する。Automation ランブックは保存だけして実行せず、タイムラインにそう記録する。OpsItem は作らない。調査結果、リソースポリシー、オンコールのローテーションは実装せず HTTP 501 を返す。AWS は 2025 年 11 月 7 日に新規顧客の受け付けを停止したが、シミュレーターは Incident Manager を有効化済みのアカウントとして扱う。対応計画ごとの月 200 件のインシデント上限は公式ページに超過時の挙動が書かれていないため強制しない。API リファレンスは X-Simulator-Service ヘッダーを必須かつ既定値付きで示し、Scalar の Send が Incident Manager に届く。

[Amazon EventBridge](../aws-eventbridge.md) は、カスタムイベントバスへの `PutEvents` を有効なルールのイベントパターンと照合し、同一トランザクション内で標準 SQS キュー、同じリージョンの別のカスタムバス、または Incident Manager の対応計画へ配信する。パターンは文書化した演算子の部分集合だけを受け付け、それ以外は `PutRule` と `TestEventPattern` で拒否するため、保存されたルールが黙って無視されることはない。配信の成否は1件ずつ記録し、失敗を配信済みとして数えない。スケジュールルール、デフォルトバス、API 送信先、アーカイブへの保存、リプレイ、Pipes は実装しない。

[Amazon EventBridge Scheduler](../aws-eventbridge-scheduler.md) は、スケジュールの作成と更新のトランザクションで次の呼び出しの時刻を1行として保存し、プロセス内のワーカーが1秒ごとに時刻の来た行を処理する。呼び出し、試行の記録、次の時刻の計画は1つのトランザクションで確定するため、SQS、SNS、イベントバスへの配信が二重になることも、記録だけが残ることもない。Lambda 関数だけは、受け付けたイベントを同じトランザクションで保存し、確定の後に実行して、結果を記録に書き足してからイベントを消す。停止で中断した関数は次の起動でもう一度実行する。ターゲットの呼び出しは毎回スケジュールの実行ロールの信頼ポリシーと許可で判定する。停止中に過ぎた時刻は `SKIPPED` と記録し、後から呼び出さない。負荷で遅れた時刻は、記録を偽らずに遅れて呼び出す。試行の一覧は運用者だけが `POST /_simulator/v1/scheduler/invocations` に `{"region"}` を送って読む。cron の解釈は Data Lifecycle Manager と同じ `cron.go` を使う。

[Amazon EventBridge Pipes](../aws-eventbridge-pipes.md) は、プロセス内のワーカーが `RUNNING` のパイプの標準 SQS キューまたは Kinesis ストリームをパイプのロールの権限で読み、フィルター、任意の Lambda エンリッチメントを経て、標準 SQS キュー、標準 SNS トピック、Kinesis ストリーム、Lambda 関数、カスタムイベントバスへ渡す。SQS、SNS、Kinesis、イベントバスへの書き込みと、元メッセージの削除またはシャードごとの読み取り位置の更新は同一トランザクションで行い、関数の実行はトランザクションの外で行う。関数へ渡すバッチは 256 KiB で区切り、残りは次の呼び出しで渡す。配信に失敗したキューのメッセージは削除せず、可視性タイムアウト後に再び読み、キューの `RedrivePolicy` の回数に達すると SQS がデッドレターキューへ移す。ストリームはシャード内の順序を保ち、失敗したレコードから読み直す。対応しないソース、送り先、ログ出力先、バッチウィンドウは名前を示して拒否する。

[Amazon EventBridge Schemas](../aws-eventbridge-schemas.md) は、カスタムレジストリ、スキーマ、全バージョンの内容を保存する。内容か型を変える `UpdateSchema` は、スキーマの行と新しいバージョンの行を1つのトランザクションで書く。バージョン番号は再利用しない。ディスカバラー、コードバインディング、AWS が提供するレジストリは実装せず、イベントをスキーマで検証しない。

Amazon EBS は、ボリュームとスナップショットを EC2 Query API の、ブロックの読み書きを EBS direct API の操作として提供し、両者が `internal/aws/catalog/ebs_store.go` の同じ状態を使う。512 KiB のブロックは SHA-256 をキーに一度だけ保存し、ボリュームとスナップショットは番号からの対応表だけを持つ。このため、スナップショットから作ったボリュームやコピーは内容を引き継ぎ、どこからも参照されない内容は最後の参照とともに消える。ゲストから見えないアタッチは成功させず、`AttachVolume` は拒否する。スナップショットのロック、アーカイブ、共有の設定、ごみ箱の期限は `ebs_protection.go` が文書の一部として保存し、読み取り時の時計から状態を決めるので、期限のための常駐処理はない。削除の入口は `DeleteEBS` だけで、ロックの拒否とごみ箱（`rbin` の保持ルール）への移動をそこで行うため、Data Lifecycle Manager や Elastic Disaster Recovery の削除にも同じ規則が働く。ごみ箱の中のものは、使用中を読む関数からは見えない。[操作と上限の仕様](../aws-ebs.md)

[VPC とサブネットに追加した CIDR ブロック](../ec2-vpc-addresses.md) は `aws_ec2_cidr_blocks` に保存し、VPC とサブネットの保存済みの行の形は変えない。追加したブロックの `local` ルートは保存せず、`DescribeRouteTables` が読み取り時に合わせる。IPv6 ブロックは文書用の `2001:db8::/32` から割り当て、転送はしない。[マネージドプレフィックスリスト、DHCP オプションセット、サブネットの CIDR 予約](../ec2-vpc-configuration.md) は EC2 のカタログ宣言として持つ設定の記録で、パケットの経路はどれも読まない。プレフィックスリストの項目は、それを持つ版の範囲とともに `aws_ec2_prefix_list_entries` に一度だけ保存し、その量をカタログ全体のメタデータの上限に数える。VPC、サブネット、EBS、タグの一覧と、EC2 のカタログの一覧の `Filter` は、`internal/aws/catalog/ec2_filters.go` の同じ照合を使う。正規表現は使わず、手間は値の長さと事実の長さの積を超えない。

[Elastic IP アドレスとネットワークインターフェイス](../ec2-vpc-interfaces.md) も EC2 のカタログ宣言として持つ設定の記録である。アドレスは文書用の `198.51.100.0/24` から割り当て、全リージョンで重ならない。関連付けはアドレスの行だけに保存し、インターフェイスの側は読み取り時に合わせる。サブネットで使用中のアドレスは、インターフェイスの行と EFS のマウントターゲットの行から同じ関数で求める。シミュレーターのインスタンスは CloudFormation が所有するネットワークで動くので、インターフェイスのアタッチは拒否する。

[セキュリティグループのルール](../ec2-vpc-security-group-rules.md) は、ID とタグを持つカタログの行（`internal/aws/catalog/vpc_security_group_rules.go`）に1つの送信元または宛先ごとに保存する。グループの行は従来どおり native の EC2 が持ち、`DescribeSecurityGroups` はこの行を読み取り時に合わせる。ほかのグループを参照するルールは、ロードバランサーなどと同じ `aws_ec2_endpoint_refs` で参照先の削除を止める。ID のない以前の表のルールは、起動時に1回、1つのトランザクションで行に移し、表を消す。CloudFormation のスタックのグループでは、`RevokeSecurityGroupIngress` だけがルールを消せる。動いている仮想マシンのネットワークは、変更と通信を1つのロックで順番に行い、止めずに新しいルールに従う。接続を許可するかどうかは、最初のパケットの前に1回だけ決める。

[AWS Site-to-Site VPN](../aws-vpn.md) は、カスタマーゲートウェイ、仮想プライベートゲートウェイ、VPN 接続を EC2 のカタログ宣言（`internal/aws/catalog/vpn.go`）として持つ。接続は設定の記録として `available` になるが、トンネルは交渉しないため、`VgwTelemetry` の2本は理由付きで常に `DOWN` である。事前共有鍵は生成も受け取りも保存もせず、`CustomerGatewayConfiguration` は返さない。VPC のルートテーブルからゲートウェイへのルートは、既存のルートの行の形を変えずに `aws_ec2_gateway_routes` に保存し、`DescribeRouteTables` が読み取り時に合わせる。ゲートウェイが VPC から外れたルートは `blackhole` と表示する。

[AWS Transit Gateway](../aws-transit-gateway.md) は、トランジットゲートウェイ、VPC アタッチメント、ルートテーブルを EC2 のカタログ宣言（`internal/aws/catalog/transit_gateway.go`）として持つ。関連付けと伝播先はアタッチメントに、静的ルートはルートテーブルに保存する。伝播ルートは保存せず、アタッチ済みの VPC の CIDR から読み取りのたびに求める。`GET /_ec2/route` は、保存済みの VPC とトランジットゲートウェイのルートテーブルを最長プレフィックス一致でたどり、サブネットから宛先アドレスへの行き先を答える。これはシミュレーター独自の判定で、パケットは送らず、戻りの経路、セキュリティグループ、ネットワーク ACL は評価しない。

[AWS Direct Connect](../aws-direct-connect.md) は、接続、仮想インターフェイス、Direct Connect ゲートウェイと、ゲートウェイの関連付けと提案をカタログ宣言（`internal/aws/catalog/directconnect.go`、`directconnect_associations.go`）として持つ。回線、ルーター、BGP セッションがないため、関連付けは理由付きで `associating` のまま進まない。トランジットゲートウェイとの関連付けは、同じトランザクションで EC2 の `pending` のアタッチメントを作り、削除時に消す。仮想プライベートゲートウェイを VPC から外すと、その関連付けも消える。`GET /_ec2/route` は Direct Connect に何も転送しない。

[AWS Interconnect](../aws-interconnect.md) は、Direct Connect ゲートウェイから相手側の環境への接続を、チームごとの SQLite に保存する（`internal/aws/catalog/interconnect.go`）。環境は公式 API に作成操作がないため、オペレーターが `--interconnect-environments-file` で渡す合成データの JSON（起動時に公式の形で厳密検証し、不正なら起動を止める）だけを返す。相手のポータルも回線もないので、接続は公式の初期状態 `requested` から進まない。提案の受け入れと、住所を相手に送る検索は 501 で断る。カタログの JSON サービスに CBOR で届いた要求には、501 を CBOR で返す。

Amazon S3 Glacier は、ボールトのアーカイブ本体と取り出しジョブをチームの SQLite に保存する。UploadArchive は本文の SHA-256 ツリーハッシュを照合し、ジョブの状態は常駐処理を置かずにエンジンの時計から求める。インベントリは inventory-retrieval ジョブの開始時に確定する。DeleteVault は、アーカイブが残るボールトと、前回のインベントリ以降に書き込みのあったボールトを拒否する。S3 の Glacier 系ストレージクラスとは状態を共有しない。[操作と上限の仕様](../aws-glacier.md)

[AWS Private CA](../aws-private-ca.md) は、認証局ごとに Go 標準ライブラリで生成した鍵ペア、署名要求、インストール済みの CA 証明書、発行済み証明書をチームの SQLite に保存する。秘密鍵はシミュレーター内だけのソフトウェア鍵で、どの操作も返さない。発行では、認証局の ARN に対する IAM 評価と CSR の署名検証を通った要求だけを 3 種類のテンプレートで署名する。失効はローカルの記録にとどまり、CRL と OCSP 応答は生成しない。認証局を削除すると、外部キーの連鎖により鍵の行と証明書も同じトランザクションで削除され、以後どの操作もその鍵を読み出すことも使うこともできない。ただし SQLite は secure_delete を有効にしていないため、鍵のバイト列は再利用されるまでデータベースファイルの空きページに残ることがある。

[AWS Certificate Manager](../aws-acm.md) は、認証局の ARN を指定した証明書リクエストに限り、シミュレーター内の Private CA の認証局が署名した証明書を即時に発行し、鍵ペアと証明書チェーンをチームの SQLite に保存する。インポートした証明書も、証明書・秘密鍵・チェーンを実際に解析し、鍵の不一致や期限切れ、暗号化された鍵を拒否したうえで同じ表に保存する。ExportCertificate は秘密鍵をパスフレーズで PKCS #8 (PBES2) 暗号化して返し、インポートした証明書は拒否する。認証局を指定しないパブリック証明書は PENDING_VALIDATION で始まり、鍵も証明書も持たない。DNS 検証を指定した場合は、証明書を読み取る時点で、各ドメインの CNAME レコードがシミュレーター自身の Route 53 のパブリックホストゾーンに名前も値も一致して存在するかを調べ、全ドメインが確認できたときだけ、発行者名に「not publicly trusted」と明記したローカルのテスト用認証局が 198 日間有効な証明書を発行する。テスト用認証局の鍵は同じデータベースに置き、どの操作からも返さない。メール検証（既定値）はメールを送らないため保留のままである。未発行の間 GetCertificate と ExportCertificate は RequestInProgressException を返し、モデルの記載どおりリクエストから 72 時間後に読み取り時点で VALIDATION_TIMED_OUT になる。発行済みのパブリック証明書は、リクエスト時に Options.Export を ENABLED にしたものだけをエクスポートできる。RenewCertificate はエクスポート済みで ISSUED のプライベート証明書だけを、同じ認証局が新しい鍵で即時に再署名して更新し、RevokeCertificate はエクスポート済みの証明書をユーザーガイドが挙げる 4 つの理由で恒久的に REVOKED にする（失効は ACM 側の記録のみで、CRL や OCSP は生成しない）。ACM による自動更新、他サービスでの使用状況は再現しない。鍵は暗号化せずにデータベースへ保存し、証明書の削除と同じトランザクションで行ごと削除される。

[Amazon Aurora](../aws-aurora.md) は RDS API の DB クラスター、DB インスタンス、DB クラスタースナップショットとして扱い、Engine が aurora-mysql または aurora-postgresql の新しいレコードだけに作成時刻を保存して、状態をリクエスト到着時にエンジンの時計で評価する（作成中 3 秒の後に available）。インスタンスは同じエンジンの既存クラスターに属し、インスタンスが残るクラスターは削除できない。スナップショットは利用可能なクラスターの設定と、その時点の SQL のテーブルと行を保持する。行の複製はスナップショットの保存と同じトランザクションで行い、スナップショットの削除で消える。データの大きさは 1 クラスター 8 MiB、全スナップショット合計 64 MiB までとし、保存時のサイズと SHA-256 を復元と複製の前に照合する。`RestoreDBClusterFromSnapshot` はそのデータを持つ新しいクラスターを作り、`CopyDBClusterSnapshot` は同じリージョン内で複製する。最終スナップショットはクラスターの削除と同じトランザクションで保存し、保存できなければクラスターもデータも残す。データを持たないスナップショット（以前のリリース、Neptune）の復元と複製は拒否する。RDS Data API の ExecuteStatement は MySQL や PostgreSQL を起動せず、シミュレーターが自ら解析する小さな SQL サブセット（CREATE TABLE、DROP TABLE、INSERT、SELECT、UPDATE、DELETE）をクラスターごとの専用テーブルに対して 1 文ずつ同一トランザクションで実行し、失敗した文は何も変えない。rds-data:ExecuteStatement と secretsmanager:GetSecretValue を状態を読む前に評価し、シークレットはネイティブ Secrets Manager の同一トランザクションで読み、ユーザー名がマスターユーザーと一致することだけを確認する。以前のリリースが保存した Aurora レコードはライフサイクルを持たないまま creating を保ち、昇格させない。

[AWS Elemental MediaLive](../aws-medialive.md) はエンコーダーを持たないため、変換が要らないチャネルだけを実行する。Dolby Digital（AC-3）と Dolby Digital Plus（E-AC-3）の音声を、公式の PassThroughSettings のとおりフレームを変えずに、自分の S3 の MPEG-TS か HLS、または自分の MediaPackage の配信エンドポイントから、自分の S3 の音声だけの HLS へ渡す。映像、AAC、字幕、ほかの出力グループなど変換が要る設定は、StartChannel が設定のパス付きで断る。外への通信はない。チャネルの State だけを正とし、1 本の背景処理が 1 秒ごとに進め、入力の切り替えを実時間で行い、読み書きと削除のたびにチャネルのロールの信頼と権限を評価する。再起動の後は RECOVERING から、その時のスケジュールの入力で始め直す。開始の直後にプロセスが 3 回落ちたチャネルは IDLE に戻す。ファイルの大きさ、フレーム数、プレイリスト、書き込みの回数に上限を置く。プル型入力（URL_PULL、MP4_FILE、TS_FILE、RTMP_PULL）をソース数から入力クラスを決めて保存し、チャネルへのアタッチを書き込みトランザクション内で検証する（入力は同一リージョンで 1 チャネルのみ、STANDARD チャネルは STANDARD 入力のみ、1 チャネル最大 20 入力）。入力の State と AttachedChannels はチャネルの変更と同じトランザクションで書き換える。チャネルのスケジュールは専用テーブルに保存し、BatchUpdateSchedule の削除と作成を 1 トランザクションで適用する。アクション名の一意性、フォローチェーンの参照、入力切り替え先のアタッチメント、最大 1500 アクションを検証する。入力の切り替え以外のアクションは保存だけで、それを含むチャネルは開始できない。CreateChannel と UpdateChannel は RoleArn への iam:PassRole を（RoleArn の無い UpdateChannel は保存済みのロールを消す）、タグ付きの作成は medialive:CreateTags を、スケジュール操作はチャネル ARN への自身のアクションを状態を読む前に評価し、拒否は ForbiddenException を返す。映像と AAC は動かない。エンコーダー、プッシュ型入力、ほかの出力グループは持たず、RestartChannelPipelines と UpdateChannelClass は HTTP 501 を返す。

AWS を有効にしたネイティブ Rust 版では、`CreateNetwork`、`DescribeNetwork`、`ListNetworks` で MediaLive のネットワーク設定を保存・取得・一覧表示できます。IP プールと経路の範囲は IPv4 CIDR 形式で指定します。設定はクラスターと関連付けず `IDLE` で保存します。実際のネットワークインターフェース設定、経路の追加、メディア配信は行いません。

[Amazon Connect Health](../aws-connect-health.md) のネイティブ API はドメイン、購読、ドメインのタグを保存する。臨床の 11 操作（コーディング、患者の要約、聞き取り、データセット、フィードバック）は選んだ操作の表に入れないため、エンジンが本文を解釈せずに HTTP 501 で断り、診療の文は SQLite にもログにも残らない。ドメインの上限 10 はアカウント単位なので、作成と同じトランザクションで全リージョンの行を数える。購読の操作は、公式の認可表に合わせてドメインと購読の両方の ARN で判定する。

運営者が自分のアカウントで「予約の練習」を開始すると、AWS プロバイダーは既存ドメインの ARN を外部キーに、架空の利用者 2 人と 3 枠の予約表を作る。コンソールと Scalar は同じローカル JSON API を使う。予約の照会・登録・変更・取消と通訳依頼の記録には、現在の版を指定する。SQLite の同一トランザクションで版を照合し、予約枠、最新 20 件の履歴、次の版を保存する。通訳依頼はスタッフ対応が必要と記録するだけで、外部への連絡はしない。練習を終了すると予約表と履歴だけが消え、ドメインの削除時にも外部キー制約で消える。購読や参加者の IAM 権限では練習を操作できない。音声、本人確認、電子カルテ、診療情報、推論は扱わない。

[AWS Elemental Inference](../aws-elemental-inference.md) は、辞書、質問セットとその版、関数、feed、予約を保存する。映像の受け取りも推論もせず、必須の項目である dataEndpoints には、名前解決できない `.invalid` の下の名前を返す。feed が使う辞書、質問セット、関数には、feed の変更と同じトランザクションで参照を書き、参照がある間は削除を断る。期限の来た予約は、その feed についての次の要求の前に、時刻の順に、1件ごとに全部の操作を適用するか何も変えないかで処理する。feed ポリシーが効くのは入口の無い GetMetadata だけなので、公式の要件で検査して保存するが、評価せず、だれにも権限を与えない。試合の情報は、開催者が起動時に指定した合成データのファイルだけから答える。

全部を置き換える更新は、カタログの操作に `Replaces` を付ける。どの項目が消えるかは書かず、`Fields` のうち要求に無い項目を、共通の処理が、新しく作ったときの値に戻すか消す。公式のモデルで必須の項目は、無ければその前に断る。記述子の `replaces` を見た画面は今の値を全部送るので、1つの項目だけを編集しても、ほかの値は消えない。読み取りの応答で名前が変わる項目は `Reads` に書く。リソース全体を1つの項目で受け取る更新（UpdateExport の `Export`、ReplaceTopicRule の `topicRulePayload`）では、その項目に今の値の全部を入れる。画面に出す項目の今の値を応答から読めない操作があると、起動時の検査が失敗する。使うのは、Elemental Inference の UpdateFeed、EventBridge Scheduler の UpdateSchedule、AppSync の UpdateDataSource、Entity Resolution の UpdateMatchingWorkflow、Cost Explorer の UpdateCostCategoryDefinition、Data Exports の UpdateExport、Bedrock の UpdateGuardrail、Lex の UpdateBot と UpdateBotAlias、SES の UpdateContactList、Image Builder の UpdateDistributionConfiguration と UpdateLifecyclePolicy、AWS IoT の ReplaceTopicRule である。固有の処理（`Handle`）を持つ操作には付けられない。

画面の「編集」が送る更新は、操作の並び順ではなく、値を受け取る更新から選ぶ。`StopPipe` のように値を受け取らない操作は選ばない。値を受け取る更新がいくつもあるリソースでは、操作の1つに `Edit` を付ける。付け忘れると、起動時の検査が失敗する。値を受け取るが編集ではない操作（`StartDeliveryStreamEncryption`）は、その項目を `Hide` に書く。

[Aurora DSQL](../aws-aurora-dsql.md) は、クラスターをチームの SQLite に設定レコードとして保存し、SQL エンドポイントは提供しない。状態遷移はバックグラウンド処理を持たず、リクエスト到着時にエンジンの時計で確定する。2つのリージョンのクラスターが同じウィットネスリージョンで互いを指定するとピアリングが成立し、削除も両方がそろってから完了する。カスタマー管理キーはネイティブ KMS の同一トランザクションで存在と有効状態を確認する。リソースベースのポリシーはバージョン付きで保存するだけで、認可には使わない。各操作はクラスターを読む前に `dsql:` アクションを評価し、拒否した要求は状態を変えない。

Amazon Data Lifecycle Manager は、ポリシーをリージョンごとにカタログの SQLite に保存し、PolicyDetails を公式モデルで検証したうえで、反映できないメンバーを拒否する。EBS ボリュームを対象とする有効なポリシーは、作成と更新のトランザクションで次のスロットを保存し、プロセス内のワーカーが実行ロールの許可だけを使って、対象タグを持つボリュームのスナップショット作成、タグ付け、件数または期間による削除を行う。1回の実行は、記録と次のスロットの計画まで1つのトランザクションで確定する。ロールが使えないときは `ERROR` に移り、有効に戻すまで何もしない。停止中に開始期限の1時間を過ぎたスロットは後から実行せず、最初の1つだけを `SKIPPED` と記録する。有効でも実行できないポリシーは、理由を `StatusMessage` に示す。既存の作成操作に権限を足さないため `iam:PassRole` がなくても保存はできるが、その許可を持つ呼び出し元がロールを設定するまで実行しない。`GET /_simulator/v1/dlm/schedules` は、各スケジュールの次回開始時刻を読み取り時に計算し、最近の実行の結果とともに返す。[仕様](../aws-dlm.md)

[AWS CodeArtifact](../aws-codeartifact.md) は、generic パッケージのバージョンとアセットのバイト列をリポジトリの行に外部キーで結び付けてチームの SQLite に保存する。PublishPackageVersion は x-amz-content-sha256 が本文の SHA-256 と一致する場合だけ保存し、GetPackageVersionAsset は保存したバイト列をそのまま返す。バージョンの状態は Published、Unfinished、Unlisted、Archived、Disposed の遷移規則に従い、Dispose はアセットを削除し、Delete と DeletePackage は行を削除する。バッチ操作は1つのトランザクションで全件成功か全件不変かのどちらかにし、変更できないバージョンは failedVersions に返して残りは SKIPPED とする。サイズと件数の上限はシミュレーター独自の値で、AWS のクォータではない。リポジトリを削除すると配下のパッケージも同じトランザクションで消える。アップストリームと外部接続は拒否し、公開レジストリから取得しない。npm や PyPI などのエンドポイントは提供しないため、GetRepositoryEndpoint と GetAuthorizationToken は 501 のままにする。ドメインとリポジトリの権限ポリシーは保存も評価もしない。[操作と上限の仕様](../aws-codeartifact.md)

Amazon Elastic Kubernetes Service は、クラスター、マネージド型ノードグループ、Fargate プロファイル、アクセスエントリーを共有カタログテーブルにリージョン別に保存し、アクセスポリシーの関連付けを専用テーブルに保存する。作成と削除はエンジン時計で5秒かかり、状態は読み取り時に評価する。Kubernetes バージョンは公式リリースカレンダーの延長サポート終了まで受け付け、クォータ（リージョンあたり100クラスター、クラスターあたり30ノードグループ、10 Fargate プロファイル、3000アクセスエントリー、ノードグループあたり450ノード）を適用する。`ACTIVE` のクラスターは、既存の HTTP の入口の `/_eks/<リージョン>/<クラスター>` で、Namespace と Pod だけの小さな Kubernetes API に答え、DescribeCluster はその URL をエンドポイントとして返す。新しいポートは開かない。認証は `aws eks get-token` のトークン（ロールのセッションが署名した `sts:GetCallerIdentity` の URL）を既存の STS の署名検査で確かめ、許可はアクセスエントリーとアクセスポリシーで決める。画面も同じ入口から名前空間と Pod を読み、利用者が貼り付けたトークンだけを送る。画面のセッションでは開かず、トークンは画面のメモリーにだけ置く。Fargate プロファイルに合う Pod は、Amazon ECS のタスクと同じ CPython/WASI でワーカーが一つずつ実行し、フェーズ、終了コード、ログは実行の結果になる。合わない Pod は `Pending` のまま理由を示す。プロファイルとの照合は書き込みのトランザクションの外で行う。エンドポイントは、`--aws-sdk-dir` で起動したときだけ HTTPS になる。`certificateAuthority` は返さず、EC2 インスタンスとアドオンは存在しない。呼び出し元の IAM ARN を知らないため、API モードでの作成者用管理者エントリーの自動作成は拒否する。CreateCluster、CreateNodegroup、CreateFargateProfile は iam:PassRole を、タグ付きの作成は eks:TagResource を状態を読む前に評価する。クラスター更新、アドオンなどは HTTP 501 のままにする。[仕様](../aws-eks.md)

Amazon Comprehend Medical は、5種類の非同期分析ジョブ（EntitiesDetectionV2、PHIDetection、ICD10CMInference、RxNormInference、SNOMEDCTInference）の Start、Describe、List と、同期の DetectPHI を扱う。ジョブはチームごとの SQLite の専用テーブルにリージョン別に保存する。臨床言語モデルは持たず、模倣もしない。抽出するのは書式で見分けられる保護対象保健情報（URL、メールアドレス、ラベル付きの ID、電話番号、日付、年齢、敬称か `Name:` 欄のある名前）だけで、規則はすべてシミュレーター独自のものとして仕様に書き、ModelVersion でその規則を名乗り、Score は常に 1 とする。StartPHIDetectionJob は応答する前にジョブを終える。DataAccessRoleArn の権限でローカル S3 の文書を読み、トランザクションの外で分析し、出力とマニフェストをジョブと同じトランザクションで書く。本文と抽出結果は、この出力オブジェクト以外には保存せず、ログにも残さない。ほかの4種類のジョブは理由を Message に記録した FAILED として保存し、S3 の読み書きもロールの引き受けも行わない。実行中のジョブが見えることはないため Stop は常に拒否し、DetectEntitiesV2、InferICD10CM などは HTTP 501 のままにする。Start は comprehendmedical の操作と DataAccessRoleArn への iam:PassRole を状態を読む前に評価し、ClientRequestToken の再送は同じジョブを返す。エンドポイントのないリージョンへの要求は拒否する。合成した文章だけを対象とし、実在の患者のデータや匿名化には使わない。[仕様](../aws-comprehend-medical.md)

[`github-app serve`](../github-app.md) は、チームごとに別プロセスで動く任意の HTTPS 窓口である。運営者が選んだローカル Forgejo の公開リポジトリについて、起動時に所有者とリポジトリの ID を固定する。合成アプリの公開鍵で JWT を検証し、選択したリポジトリだけを読めるインストールトークンを発行する。トークンの照合用ダイジェスト、権限と期限はメモリーにだけ保持し、停止時に失効する。Git の参照取得と転送の両方で権限を確かめる。Forgejo への要求はループバックに限定し、アプリの認証情報を転送しない。Lambda とビルドのコンテナからは既存のホスト割り当てでこの窓口を指す。

AWS の各サービスをどちらのエミュレーターが担当するかは、起動時に `--aws-delegation-policy` で渡す Cedar ポリシーでも指定できる。起動時に全サービス、個別に経路を選べる操作、CloudFormation のリソースの種類を評価し、担当がちょうど1つに決まらない場合はリスナーを開かずに終了する。未知のサービス名がある場合や、principal、action、resource の指定がどの要求にも当てはまらない文がある場合も同じである。`when` と `unless` の条件は、この確認の対象に含めない。書けるのは Cedar の一部だけで、それ以外は正しい Cedar でも拒否する。ファイルは2回読み、内容が違えば起動しない。ただし、その場で書き換えるファイルの変化をすべて検出できるわけではない。更新は、完成したファイルに名前を変更して置き換える。任意の経路は、許可を書くまで閉じたままにする。リソースの種類の名前は一覧と照合せず、評価結果の表示で確かめる。評価結果は既存の `--aws-route` と同じ経路表に変換するため、要求ごとの認証と転送の処理は変わらない。`--aws-route` とは併用できない。[仕様](../aws-service-routing.md#name-the-owners-in-a-policy-file)

AWS Emulator との併用に要る準備は、利用側の起動スクリプトではなく Tenka が受け持つ。`--aws-emulator-dir` だけを指定した場合は、バイナリに同梱した既定のポリシーで担当を決める。既定のポリシーは、確認に使った AWS Emulator のリビジョンとともに Tenka のリリースごとに管理する。エミュレーターは版を答えないため、起動時に版の一致は確かめない。`--aws-support-dir` を指定した場合に限り、公開 Lambda レイヤーと、ビルドと関数のコンテナイメージを用意する。レイヤーは、版と SHA-256 を固定した目録に従って PyPI の公開パッケージから最初の利用時に組み立てる。イメージは、ベースイメージをダイジェストで固定した Dockerfile から最初の起動時にビルドする。同梱しないのは、バイナリを単独で配布できる大きさに保ち、使わない人に取得をさせないためである。本体が外部のクラウドを呼び出さない原則は変わらず、取得先は公開パッケージの配布元だけで、利用者のデータは送らない。[仕様](../aws-service-routing.md#start-next-to-an-aws-emulator)

ネイティブ Rust 版も `--aws-emulator-dir` と `--aws-route` を持ち、既定の担当は Go 版と同じである。`--aws-delegation-policy` と `github-app serve` はまだない。`--help` には、その版で使えるものだけを表示する。Go 版との比較には AWS Emulator の代役を使っており、公式の AWS Emulator の隣ではまだ動かしていない。

AWS Emulator に委譲した [ZIP 形式の Lambda 関数](../aws-service-routing.md#zip-functions-in-the-aws-emulator) は、コンテナエンジンを指定しても委譲先で実行する。実行環境ごとのメモリー消費と接続先を利用者が意図せず変えないため、コンテナ実行はイメージ形式の関数に限る。Node.js の互換レイヤーは、実行環境にある `Buffer` の `UInt` メソッドに対応する `Uint` の別名を補う。

同じディレクトリに、AWS のアカウントでは一度だけ行う設定も残す。対象は、運営者が登録した Systems Manager のパラメーターと Shield Advanced の契約に限る。変更が成功するたびに AWS Emulator から読み直した内容を AES-256-GCM で暗号化して保存し、次の起動時に、利用者の要求より先に登録し直す。要求が待つのは、AWS Emulator が応答を始めてから 20 秒までとし、エミュレーター側の障害で登録できない設定は、その後も登録を試み続ける。AWS Emulator だけを再起動すると設定が失われるため、ロールが保存済みの設定を変えるときは、先にその設定を登録し直す。こうすると、存在しない場合だけ作る要求が、運営者の値を置き換えることはない。値は画面にもログにも出さない。設定がなくても起動し、使った時点で AWS と同じエラーを返す。スタックや関数が作ったパラメーターは、作った側が作り直すため残さない。運営者がスタックのパラメーターを上書きした場合も残さず、その旨をログに出す。先に登録すると、スタックが同じ名前を作れないためである。

[既存メソッドの応答の変更](../aws-service-routing.md#change-the-responses-of-a-method-that-exists) は、既定のポリシーで Tenka が受け持つ。公式エミュレーターの CloudFormation は、応答を持つメソッドの応答を追加、変更、削除できない。Tenka は REST API ごとにカスタムリソースを 1 つ加え、公式エミュレーターの API Gateway で応答を変える。メソッドとステージの所有者は CloudFormation のままとし、エミュレーターには作成時の応答と最初のデプロイを見せ続ける。こうすると、既存のスタックを作り直さずに更新できる。デプロイはその時点のメソッドの写しなので、応答を変えた後に別のデプロイを作り、ステージに割り当てる。カスタムリソースをデプロイより先に置く方式は採らない。エミュレーターは、カスタムリソースを待つ資源より先に古いデプロイを削除し、それを使うステージまで失わせるためである。管理中のメソッドで統合の変更がリクエストテンプレートとパススルー設定に限られるときは、ヘルパーが UpdateIntegration で変更する。これにより、別のメソッドが先に失敗しても統合の応答は失われない。ヘルパーはスタックの権限でステージとデプロイの一覧を読み、対象ステージの存在と不要な写しを削除する権限を変更前に確認する。ヘルパーに更新の巻き戻しが届いた場合は、応答とステージのデプロイを以前のものに戻し、失敗した更新の写しだけを削除対象にする。

[API Gateway のメソッド更新](../aws-service-routing.md#update-api-gateway-methods) は、運営者が委譲ポリシーで `AWS::ApiGateway::Method` を Tenka に割り当てた場合に限り、同じスタックの REST API とパスを参照する MOCK 統合を対象とする。CloudFormation が呼ぶカスタムリソースから、公式エミュレーターの API Gateway にメソッド、応答、統合を設定する。スタックの所有関係と権限を調べ、変更後の設定を読み戻す。統合の置き換えで失われる応答は再登録し、途中で失敗した場合は以前の設定への復旧を試みる。既定では公式エミュレーターが担当する。

`AWS::StepFunctions::StateMachine` を Tenka に割り当てると、ステートマシンから始まる CodeBuild のビルドを Tenka が実行する。該当する Task は、Step Functions のアクティビティに置き換える。Tenka はそのワーカーとして、実行の履歴とロールの権限を確認してからビルドを 1 回だけ始め、結果を返す。実行の状態と履歴は AWS Emulator が持つ。

[CloudFormation のリソース委譲](../aws-service-routing.md#cloudformation-resource-providers) は使い捨ての環境で明示的に有効にする。変更セットの ARN とスタックの ARN を照合する。委譲先が作成した物理リソースに対してログ設定を登録し、読み戻してから完了を返す。CloudFront 用の Web ACL を Tenka が管理する構成では、ルールとログ設定を同じ所有者に置く。管理 API の検証範囲にリクエストの遮断は含まない。 一覧取得では対象リージョンの委譲スタックがすべて確定し、1 回の応答で各 ARN と名前が一意に一致した場合に限り、それぞれの出力を対応するスタックに加える。

AWS Emulator の CloudFormation が作成したプロジェクトには、明示指定の `--aws-route codebuild=tenka --aws-route codebuild.projects=aws-emulator --aws-route iam=aws-emulator` を使う。プロジェクトと IAM は AWS Emulator が管理し、実行とビルド履歴は Tenka が管理する。組み込みコマンドはどちらのプロジェクトでも通常のバイナリで実行できる。ソースを保管する S3 は独立して選べる。新規実行時に署名付きでプロジェクトを取得し、ロールの信頼と権限を確認する。履歴は ARN と作成時刻で世代を区別する。取得失敗時には別のストアに切り替えない。

[AWS CodeBuild](../aws-codebuild.md) は `NO_SOURCE` の限定コマンドを内蔵の時計で評価する。`--aws-route codebuild=tenka` を指定すると、ローカル IAM ロールの信頼関係と `s3:GetObject` の許可を検証した上で、設定した S3 から ZIP を取得できる。展開はメモリ内だけで行い、履歴には判定結果を保存する。Go バイナリはホストのコマンドやコンテナを起動しない。通常起動ではランタイムが必要なビルドは失敗する。

AWS を有効にしたネイティブ Rust 版も、Linux と macOS で CodeBuild の同じ操作に対応し、AWS Emulator と併用したときのコンテナでのビルドも行う。

ビルドごとに指定された環境変数の値は履歴に追加しない。例外として、運営者が起動時に `--codebuild-history-env` で指定した合成の識別子だけを、検証後に個々のビルドに記録できる。プロジェクトの設定には反映しない。

運営者は合成テスト専用に、別プロセスの [Node.js 24 ワーカー](../aws-codebuild.md#optional-nodejs-24-worker) を明示的に接続できる。認証付きループバックで署名を検証した運営者の要求のみを受け付ける。継承した Unix ソケットからワーカーへ検証済みの入力を送り、既定では要求 ID が一致する終了ステータスだけを受け取る。外部ツールを使うのはこの検証用ランチャーだけで、通常の起動には不要。ビルド環境にホストのファイル、認証情報やネットワークを渡さない。リージョン指定は実行先と照合し、12 桁のアカウント ID は入力データとして扱う。ロールはプロジェクトが指定する。ログ設定を省略した場合は、ロールの権限を確認してローカル CloudWatch Logs にワーカーの開始と結果だけを記録する。プロジェクトの保管先とは独立に `logs=tenka` または `logs=aws-emulator` を選べる。後者は同一リージョンの署名付き運営者リクエストに限り、ビルドのトランザクション確定後に送信する。

ビルド管理層は実行状態とプロジェクトロールの参照を提供する。AWS プロバイダーが SDK 操作、権限、接続先の組み合わせを検証する。アプリケーションの手順や成果物の名前は利用者のビルド定義に置く。既定ではワーカーに SDK 操作を許可しない。運営者は `--codebuild-allow-action` で操作を個別に選択する。

`--codebuild-nested` と `--codebuild-allow-action codebuild:StartBuild` を併用すると、ランチャーは子ビルド用の Unix ソケットをもう一本用意する。状態取得には別途 `--codebuild-allow-action codebuild:BatchGetBuilds` を指定する。親ロールで StartBuild と BatchGetBuilds をプロジェクト単位で認可し、子の実行にはそのプロジェクト自身のロールを使う。自己起動、孫の起動、ソースやビルド手順の上書きは受け付けない。親が待つ時間も実行上限に含む。Node.js 24 の install.commands と build.commands は同じ隔離シェルを使い、インストールに失敗した時点で停止する。

S3 を AWS Emulator に委譲している場合、`--codebuild-allow-action s3:GetObject` と `--codebuild-allow-action s3:PutObject` を個別に選べる。プロジェクトの権限で一度に 16 MiB までの単一オブジェクトを扱う。読み取りを許可すると、GetObject と同じ権限で HeadObject からサイズ、更新日時、ETag、コンテンツタイプを取得できる。書き込み時に CRC32 または CRC64NVME が指定された場合は、保存前に値を照合する。

運営者はランチャーの `--codebuild-node-image=sha256:…` で事前に用意したローカルの Linux イメージを指定できる。完全なイメージ ID として検証し、ボリュームを宣言したイメージは拒否する。ビルド側はイメージを選択できない。AWS CLI 用の一時設定はジョブ内に作り、S3 の単一リクエストによる転送を使う。外部ネットワークやホストの Docker ソケットは渡さない。

運営者が明示的に許可した場合に限り、隔離したワーカーから AWS Emulator の DynamoDB GetItem、PutItem とネイティブ SSM の GetParameter を個別に利用できる。各要求で実行中のビルド、リージョン、ロールの信頼関係と権限を確認する。書き込みには独立した `--codebuild-allow-action dynamodb:PutItem` が必要。条件式はテーブルを管理するサービスが評価する。更新前の値を取得する指定は拒否する。合成データのみを使用し、ワーカーの外部通信は禁止する。

運営者は `--code-connection <接続名>=<URL>[,<トークンのファイル>]` で、AWS CodeConnections の GitHub 接続を利用可能にできる。CodePipeline とそのビルドは `git` コマンドでこの URL の下のリポジトリを読む。指定しない限り接続は PENDING のままで、リポジトリへの通信はない。詳細は [CodePipeline](../aws-codepipeline.md#sources-with-a-connection) を参照。

運営者は `--hosted-zone <ホストゾーンのID>=<ドメイン名>` で、アカウントに既にある Route 53 のホストゾーンを ID ごと用意できる。Tenka は AWS Emulator に同じ名前のゾーンを作り、テンプレートと Route 53 のリクエストの ID を置き換える。指定しない限りゾーンは作らず、テンプレートも変えない。詳細は [既にあるホストゾーン](../aws-service-routing.md#hosted-zones-that-exist-already) を参照。

運営者は `--build-engine` と `--build-image` で、すべてのビルドをローカルのコンテナで実行できる。指定しない限り Go バイナリはコンテナを起動せず、これまでの動作も変わらない。特権コンテナは `--build-privileged` を付けた場合だけ使う。例外は[エミュレーターだけを知る起動スクリプト](../aws-service-routing.md#a-start-script-that-knows-only-the-emulator)で、`docker` が応答すればコンテナと特権モードのプロジェクトの特権コンテナを使い、そのことを起動時に表示する。特権コンテナはエンジンを操作できるので、使わない場合は `--build-privileged=false` を指定する。カタログがビルドの受付、フェーズの順序、履歴を管理し、AWS プロバイダーがコンテナとサービスロールのセッションを管理する。プロバイダーはセッションの取得と更新のたびに、AWS Emulator からロールの信頼ポリシーを読み、`codebuild.amazonaws.com` を許可していなければビルドを拒否する。セッションは AWS Emulator の STS が発行する。コンテナの要求はロールで署名され、対象のサービスを所有する側が認可する。コンテナはホストのポート、ボリューム、エンジンのソケットを持たず、シミュレーターとはエンジンのコマンドの標準入出力だけで通信する。シミュレーターが強制終了しても標準入力が閉じるので、コンテナは終了して削除される。実行中だったビルドは、次の起動時に `FAULT` になる。イメージは起動時に ID で固定し、取得はしない。コマンドと成果物の名前は利用者のビルド定義が持つ。ローカルイメージとの対応は、運営者が起動時に指定するか、`--aws-support-dir` を付けて Tenka に任せる。キャッシュを設定したプロジェクトとビルド仕様も実行する。ただしキャッシュは復元も保存もせず、毎回キャッシュのない状態で始まることをビルドのログに書く。CodePipeline の CodeBuild アクションも、このコンテナのビルドとして実行する。入力アーティファクトをソースとして渡し、ビルドが終わるまでアクションを実行中に保ち、出力アーティファクトとエクスポートした変数を後のアクションへ渡す。AWS Emulator と併用する場合、パイプラインのロールの許可は AWS Emulator が判定し、オブジェクトも AWS Emulator に置く。既定のポリシーは、AWS Emulator にない CodePipeline を Tenka に割り当てる。

AWS IoT Device Management は、iot モデルのモノと静的モノグループのメンバーシップ、SNAPSHOT ジョブ、ターゲットごとに 1 つのジョブ実行をチームごとの SQLite の専用テーブルにリージョン別に保存し、デバイス側は AWS IoT Jobs データプレーン（iot-jobs-data）の GetPendingJobExecutions、StartNextPendingJobExecution、DescribeJobExecution、UpdateJobExecution で実行を進める。メンバーシップと実行はモノとグループの行 ID に結び付け、同名で作り直したモノやグループには引き継がない。ジョブはキャンセルされない限り IN_PROGRESS で、保留中の実行がなくなると読み取り時に COMPLETED と評価する。デバイスが設定できる状態遷移は公式の状態表に従い（QUEUED から IN_PROGRESS、IN_PROGRESS から IN_PROGRESS、SUCCEEDED、FAILED、REJECTED）、終端状態の実行は変更しない。CancelJob と CancelJobExecution は IN_PROGRESS の実行を force 指定時だけキャンセルし、DeleteJob は即座に削除するため DELETION_IN_PROGRESS は報告しない。ターゲット 100 件とモノあたり 10 グループは公式クォータ、リージョンあたり 10000 実行と 32 MiB はシミュレーターの選択である。CONTINUOUS ジョブ、S3 のジョブドキュメント、タイマー、ロールアウト、中止、再試行、スケジュール、名前空間、テンプレート、動的グループは拒否または HTTP 501 とし、MQTT 通知は送らない。認可はサービス認可リファレンスが挙げるリソース（ジョブ、モノ、モノグループ）ごとに読み取りより前に評価する。[仕様](../aws-iot-device-management.md)

Amazon Connect は、インスタンスと配下のレコードに加えて、Flow language のフローとタスクコンタクトを扱う。フローは共有カタログ行に保存し、PUBLISHED（Status 省略時を含む）と UpdateContactFlowContent では内容を検証してから公開する。実行できるアクションは UpdateContactAttributes、Compare、UpdateContactTargetQueue、TransferContactToQueue、DisconnectParticipant に限り、遷移が戻るフローは拒否する。StartTaskContact はフロー ARN と新しいコンタクト ARN の認可後、1 つの書込トランザクション内でフローを 1 回だけ実行し、キューの MaxContacts に空きがあればタスクをキューに入れ、それ以外は CONTACT_FLOW_DISCONNECT で終了させる。コンタクトは専用テーブルにインスタンス ARN への外部キー付きで保存し、StopContact は API、7 日後の読み取り時には EXPIRED として終了を評価する（バックグラウンド処理はない）。24 か月を過ぎたコンタクトは見えなくなり、次の開始時に削除する。電話、チャット、エージェント、ルーティングは持たない。[仕様](../aws-connect.md)

Rust 版の AWS カタログは us-west-2 の DeleteProject に対応します。進行中の run があれば削除を拒否し、端末待ちの run は作成から5分で終了と判定します。プロジェクト削除時に配下のプール、アップロード、run も削除します。端末上での実行は行いません。

[AWS Device Farm](../aws-devicefarm.md) は、AWS と同じく us-west-2 で署名された要求だけを受け付け（他リージョンは ArgumentException で拒否する）、プロジェクトとデバイスプールをチームの SQLite にカタログ行として保存する。デバイスプールは自身の ARN だけで参照し、ルールは属性ごとに公式モデルが記載する演算子だけを受け付ける。CreateUpload はシミュレーター自身の URL を返し、トークンと権限のある PUT で受け取ったファイルを保存して、アーカイブ内の名前とテスト仕様の骨組みだけを検査し、SUCCEEDED か FAILED にする。デバイスフリートを持たないため、プールのルールは評価せず、実行は PENDING_DEVICE で待った後に COMPLETED／ERRORED で終わり（StopRun なら STOPPED）、テストの成功は決して報告しない。DeleteProject は有効な実行があれば拒否し、なければプール、アップロードとそのファイル、実行をタグとともに同じトランザクションで削除する。

Amazon Augmented AI は、SageMaker のカスタムタスク型フロー定義から開始したヒューマンループの Start、Describe、List、Stop、Delete だけを専用テーブル aws_a2i_human_loops にリージョン別に保存する。ワーカーポータル、ワークチーム、人間のレビュー担当者は持たない。ループは InProgress のまま残り、チームのオペレーターだけが呼べる制御 POST /_simulator/v1/a2i/human-loops で、フロー定義の TaskCount と同数の合成回答を与えたときに Completed になる。この制御は AWS の API ではない。完了時には、フロー定義の RoleArn（sagemaker.amazonaws.com を信頼するローカル IAM ロール）のポリシーで s3:PutObject を評価し、出力データのガイドが定めるキーに output.json をローカル S3 へ書き込む。書き込みと状態の変更は 1 トランザクションで行い、拒否されたときは何も書かない。Start は flow-definition の ARN に対して sagemaker:StartHumanLoop を評価し、同じ名前、フロー定義、入力でまだ InProgress の再送には同じ ARN を返す。それ以外の名前の再利用は ConflictException とし、フロー定義ごとの実行中ループ数は文書の上限（5,000、Mechanical Turk のワークチームは 1,000）までとする。Textract や Rekognition の組み込みタスク型、KMS で暗号化した出力、タスクの期限切れ、Failed 状態は扱わない。CreateFlowDefinition は RoleArn への iam:PassRole を評価する。SageMaker のガイドは A2I を新規顧客に提供しないと記しているが、Simulator はこの制約を再現しない。有限モデル `formal/A2IHumanLoops.tla` は実装の証明ではない。[仕様](../aws-a2i.md)

Amazon Rekognition は、DetectLabels の IMAGE_PROPERTIES だけを PNG または JPEG の画素から計算する。主要色、明るさ、コントラスト、シャープネスの計算規則はシミュレーター独自のもので、AWS の値とは比較できない。寸法、画素数、JPEG のスキャン数は復号の前に制限し、同時に復号する画像は 1 枚だけにする。顔、ラベル、動画内の人物を認識するモデルは持たない。運用者が AWS の API ではない制御 POST /_simulator/v1/rekognition/media でファイルの SHA-256 ごとに宣言した合成データだけを返し、宣言のないファイルは「見つからない」とは答えずに拒否する。実在する人物の画像は宣言できない。宣言した顔は 8 個の数のベクトルを持ち、類似度はその余弦の 100 倍とする。コレクションの顔はカタログの子リソースとして保存し、FaceCount は顔と同じトランザクションで更新し、コレクションの削除で顔も消す。StartFaceSearch は動画を復号せず、応答までに検索を終えて結果を専用テーブル aws_rekognition_face_searches に 7 日間、最新の 50 件まで保存する。AWS が 2026 年 4 月 30 日に新規顧客への提供を終えたメディア分析ジョブとストリームプロセッサーは HTTP 501 で拒否する。[仕様](../aws-rekognition.md)

Amazon GameLift Servers は、ビルド、Anywhere フリート、登録済みコンピューティングをチームごとの SQLite にリージョン別に保存する。CreateBuild は StorageLocation を必須とし、gamelift:CreateBuild、RoleArn への iam:PassRole、タグ指定時の新しい ARN への gamelift:TagResource（サービス認可リファレンスの依存アクション）を評価した後、同じトランザクション内でロールが gamelift.amazonaws.com を信頼し s3:GetObject（ObjectVersion 指定時は s3:GetObjectVersion）を許可していること、同じリージョンのバケットにオブジェクトが存在することをローカル S3 で確認してから READY のビルドを保存する。ファイルは複製も展開もしない。CreateFleet は ComputeType ANYWHERE と既存のカスタムロケーションだけを受け付けて ACTIVE のフリートを作り、EC2 ホスティング、Realtime スクリプト、Agent 用のメンバーは拒否し、タグ指定時は gamelift:TagResource も評価する。aws: で始まるタグキーは作成時に拒否する。RegisterCompute、DescribeCompute、ListCompute、DeregisterCompute はフリート ARN で認可し、DeleteFleet はコンピューティングと共にフリートを削除する。ビルド 1,000、Anywhere フリート 30、フリートあたりコンピューティング 100、ロケーション 10 の公式クォータを書き込みトランザクション内で数える。ゲームサーバープロセスは動作せず、サーバー SDK の WebSocket エンドポイントも提供しない。代わりに、運営者だけが使える `POST /_simulator/v1/gamelift/server-reports` で、登録済みコンピューティング上の合成プロセスがサーバー SDK で伝える内容（ProcessReady、ActivateGameSession、AcceptPlayerSession、RemovePlayerSession、ProcessEnding）を報告する。CreateGameSession は、報告済みで未使用のプロセスがなければ FleetCapacityExceededException を返す。ゲームセッションは報告があるまで ACTIVATING のままで、TerminateGameSession の後もプロセスの終了の報告まで TERMINATING にとどまる。状態は保存せず、報告の時刻から求める。プロセス、ゲームセッション、プレイヤーセッションは専用の SQLite テーブルに保存し、終わっていないセッションが必ず 1 つのプロセスを持つことを制約で保証する。プレースメントとマッチメイキングは HTTP 501 のままにする。[仕様](../aws-gamelift-servers.md)

[Oracle Database@AWS](../aws-oracle-database.md) は、ODB ネットワーク、Exadata インフラストラクチャ、Exadata VM クラスター、Autonomous VM クラスターをチームの SQLite にリージョン別のカタログ行として保存する。Oracle Cloud Infrastructure を持たないため、すべてのリソースは理由を statusReason に記録した FAILED として保存し、AVAILABLE にはならず、OCID や容量も返さない。VM クラスターは同じアベイラビリティーゾーンの既存のインフラストラクチャとネットワークを必要とし、ホスト名はネットワーク内で大文字小文字を区別せず一意、clientToken は24時間同じ結果を返す。使用中のネットワークとインフラストラクチャの削除は拒否する。各操作はサービス認可リファレンスの依存アクション（CreateDbNode、DeleteDbNode、タグ付き作成の TagResource）を含めて状態を読む前に評価し、拒否は API リファレンスどおり HTTP 400 で返す。データベースサーバー、ノード、ピアリング、オンボーディングは HTTP 501 のままにする。

AWS Elemental MediaPackage は、ライブのチャネルとオリジンエンドポイント、VOD のパッケージンググループとパッケージング設定をチームごとの SQLite にリージョン別に保存する。オリジンエンドポイントは既存のチャネルの下に、パッケージング設定は既存のパッケージンググループの下にだけ作成でき、子を持つチャネルとグループの削除は拒否する。HLS、DASH、MSS、CMAF のどのパッケージでも Encryption（SPEKE による DRM）は UnprocessableEntityException で拒否し、鍵サーバーへの接続も暗号化も行わない。UpdateOriginEndpoint は API リファレンスどおり省略した変更可能な属性を既定値に戻す。作成時のタグには TagResource、Authorization の SecretsRoleArn には iam:PassRole を評価し、拒否は ForbiddenException（HTTP 403）で返す。チャネル 30、チャネルあたりエンドポイント 10、パッケージンググループ 10、グループあたり設定 10 の公式クォータを書き込みトランザクション内で数え、超過は TooManyRequestsException（HTTP 429）で返す。チャネルは、エンコーダーが送る HLS（MPEG-TS のセグメントとプレイリスト）を取り込み URL への PUT で受け、HLS のエンドポイントは届いたセグメントをそのまま `Url` から配信する。どちらの URL もゲートウェイの通常の認証を通り、取り込みはチャネルの RotateIngestEndpointCredentials、再生はエンドポイントの DescribeOriginEndpoint で認可する。取り込み用のパスワードは発行も保存もしない。セグメントはチャネルの行に結び付けて同じ SQLite に上限付きで保存し、行が消えるとトリガーで消す。パッケージ化のし直しはせず、DASH、CMAF、MSS、CDN 認証、VOD のアセット操作は HTTP 501 とする。[仕様](../aws-mediapackage.md)

AWS Deadline Cloud は、ファーム、キュー、フリートを汎用カタログの記録として保存し、ジョブ、ステップ、タスクを専用テーブル aws_deadline_jobs、aws_deadline_steps、aws_deadline_tasks にリージョン別に保存する。CreateJob は Open Job Description（jobtemplate-2023-09、JSON または YAML）のテンプレートを解釈し、ジョブとタスクのパラメーター、{{Param.<name>}} の参照、ステップの依存関係から、ステップとタスクの組み合わせを作る。combination 式、CHUNK[INT]、拡張、ジョブ添付ファイルは拒否し、循環する依存関係は Schedule jobs のページどおり CREATE_FAILED のジョブとして保存する。ワーカー、セッション、レンダリングエンジンは持たず、タスクを実行しない。タスクの状態は UpdateJob、UpdateStep、UpdateTask でのみ変わり、Developer Guide の Modify a job のページが定める効果（再キュー、キャンセル、失敗、成功、一時停止）と、依存先の成功で依存元を READY にし、失敗やキャンセルで依存元をキャンセルする規則に従う。アーカイブは FAILED、CANCELED、SUCCEEDED、SUSPENDED、NOT_COMPATIBLE のジョブだけに許し、アーカイブ後の変更は ConflictException とする。ジョブは投入から 120 日後に読み取り時に消える。ステップ数、タスク数、依存数、ファーム、キュー、フリートの数は公式のクォータに従う。ジョブ、ステップ、タスクの操作は参照前にジョブ ARN で認可し、CreateQueue、CreateFleet、UpdateQueue、UpdateFleet は roleArn への iam:PassRole を、タグ付きの作成は deadline:TagResource を評価する。有限モデル `formal/DeadlineTaskLifecycle.tla` は実装の証明ではない。[仕様](../aws-deadline-cloud.md)

Amazon Chime SDK は、meetings の会議と参加者、identity の AppInstanceUser、messaging のチャネルとメンバーシップをチームごとの SQLite の専用テーブルに保存する。メディアサーバーを持たないため、会議には MediaPlacement を返さず、参加者の JoinToken はランダムな値として保存するだけで受け付けるものはない。会議は DeleteMeeting でだけ終了し、参加者と JoinToken も同時に削除する。文字起こし、メッセージ、モデレーター、チャネルフローなどは HTTP 501 のままにする。参加者数は MeetingFeatures の MaxCount（既定 250、FHD/UHD では 25）、同時会議数は 250、チャネルのメンバーシップは 10,000、AppInstanceUser は 100,000 という公式の上限で拒否する。messaging の操作は x-amz-chime-bearer が同じアプリインスタンスの AppInstanceUser であることを要求し、IAM は bearer とチャネルの ARN に対して状態を読む前に評価する。RESTRICTED チャネルにメンバーを追加できるのはモデレーターだけという公式の規則を守り、作成者を唯一のモデレーターとする扱いはシミュレーターの選択として明記する。[仕様](../aws-chime-sdk.md)

Amazon Polly は発音レキシコン（PutLexicon、GetLexicon、ListLexicons、DeleteLexicon）を、チームごとの SQLite の専用テーブルに保存する。PLS 文書は検証し、Alphabet、LanguageCode、LexemesCount、Size を保存時に導出する。DescribeVoices は、固定したモデルが知る 100 の音声について、公式ガイドの表にある言語、性別、エンジンを参照データとして返す。エンジンはリージョンごとの提供範囲に従う。音声エンジンを持たないため、一覧の音声は発話できず、SynthesizeSpeech と音声合成タスクは HTTP 501 で拒否し、音声の生成、S3 への書き込み、完了済みタスクの報告は行わない。[仕様](../aws-polly.md)

[AWS Security Hub](../aws-security-hub.md) は、Security Hub CSPM のハブ、3 つの標準とそのコントロールの有効・無効、メンバー記録、既定 product ARN のカスタム finding を Region ごとにチームの SQLite に保存する。BatchImportFindings は公式の ASFF 形状と文書化された規則で検証し、UpdatedAt が新しい場合だけ更新し、顧客が BatchUpdateFindings で変更した属性を上書きしない。finding は ACTIVE で 90 日、ARCHIVED で 30 日後に読み取り時の時計で失効する。セキュリティチェックの実行、他アカウントへの招待、EventBridge への送信、V2 操作は行わず、未対応の操作は 501 を返す。

Amazon WorkSpaces は、ディレクトリ登録、BYOL イメージ、カスタムバンドル、WorkSpace（Personal）をチームごとの SQLite の専用テーブルにリージョン別に保存する。デスクトップ、ボリューム、ネットワークインターフェース、ドメインコントローラーは存在せず、登録・インポート・作成・起動・停止・終了・登録解除の各段階はエンジンの時計で 2 秒後に読み取り時に完了する。AWS Directory Service のディレクトリはドメインコントローラーのない記録であるため DirectoryId による登録は拒否し、WorkspaceDirectoryName と CUSTOMER_MANAGED または AWS_IAM_IDENTITY_CENTER の登録だけを受け付ける。登録時はネイティブ IAM の workspaces_DefaultRole とネイティブ EC2 のサブネット（同一 VPC、別アベイラビリティーゾーン）を書き込みトランザクション内で確認する。起動と停止は AutoStop の WorkSpace に限り、WorkSpace 1、イメージ 40、バンドル 50、ディレクトリ 50 の既定クォータを適用する。AMI、IAM Identity Center、Secrets Manager の参照先は解決せず、AWS 提供の公開バンドル、タグ、再起動や変更系の操作は拒否または HTTP 501 とする。[仕様](../aws-workspaces.md)

AWS Transform MGN（Application Migration Service）は、同じリージョンのネイティブ S3 にあるインベントリ CSV を StartImport で読み込み、ソースサーバー・アプリケーション・ウェーブを行ごとに作成または更新して、チームごとの SQLite に保存する。読み込みの前に mgn:StartImport とオブジェクトへの s3:GetObject を評価し、タグを付ける行ではリソースごとに mgn:TagResource を評価する。各行は SAVEPOINT で適用し、失敗した行は何も残さずインポートエラーとして記録する。レプリケーションエージェントは動作しないため、サーバーは、チームの運営者がディスクの内容を渡すまで PENDING_INSTALLATION のままである。渡す手段と EBS スナップショットへの保存、テストとカットオーバーのジョブは、次の AWS Elastic Disaster Recovery と `source_servers.go` を共有する。ジョブは EBS ボリュームを作るが、インスタンスは起動しない。切断・アーカイブ・削除、起動設定とレプリケーション設定の参照と更新、アプリケーションとウェーブへの関連付けは行い、ライフサイクル状態は、ディスクの内容を持つサーバーだけ変更でき、CUTOVER への変更は拒否する。複製の開始や停止とカットオーバーの確定は HTTP 501 を返す。有限モデル MGNInventory は関連の整合性、アプリケーションごとのクォータ、切断後だけのアーカイブ、ディスクの報告がないサーバーが起動可能にならないこと、拒否された行が何も書かないことを検査するが、実装の証明ではない。[操作と制限](../aws-mgn.md)

AWS Elastic Disaster Recovery は、ソースサーバーのディスクを、レプリケーションエージェントの代わりにチームの運営者が運営者専用の `POST /_simulator/v1/source-servers/disks` で渡す。1回の報告を1つの復旧時点とし、ディスクごとに `ebs_store.go` の EBS スナップショットを1つのトランザクションで作る。StartRecovery は選んだ時点から EBS ボリュームを作り、ブロックの対応表のチェックサムを報告時の記録と比べる。インスタンスは起動しないため、ジョブは `COMPLETED`、サーバーの起動結果は必ず `FAILED` とし、作ったものと行わなかったことをジョブログに書く。エージェントはつながらないため、複製の状態は `CONTINUOUS` とせず、`AGENT_NOT_SEEN` を伴う `STALLED` とする。起動の呼び出し元には、AWS の管理ポリシーと同じく `ec2:CreateVolume` と `ec2:CreateTags` も求める。[仕様](../aws-drs.md)

[AWS Shield](../aws-shield.md) は、Shield Advanced のサブスクリプション、保護、保護グループ、対応チームのアクセス設定、緊急連絡先をチームの SQLite に保存する。サブスクリプションは1年のコミットメントをエンジンの時計で数え、AutoRenew の変更は期間の最後の30日に限り、削除はコミットメントの完了後に限る。保護の対象は、シミュレーター自身のストアで存在を確認できる CloudFront ディストリビューション、Route 53 ホストゾーン、Application Load Balancer、Global Accelerator の標準アクセラレーターだけで、それ以外の種類と存在しないリソースは InvalidResourceException で拒否する。保護グループのメンバーは読み取り時に存在する保護から計算する。攻撃は検知も緩和もしない。攻撃記録は、運用者が管理者トークンで `POST /_simulator/v1/shield/attacks` に渡した合成データだけで、その時点で保護されているリソースに限り、AttackId は必ず `synthetic-` で始まる。ListAttacks、DescribeAttack、DescribeAttackStatistics はこの記録から答え、記録がなければ一覧は空、統計はゼロ、DescribeAttack は仕様どおり AccessDeniedException を返す。対応チームのロールやバケット、連絡先は保存するだけで、誰にも連絡せず何も引き受けない。ヘルスチェックや Web ACL に依存する操作は検証できないため HTTP 501 で拒否する。各操作は状態を読む前に `shield:` アクションを評価し、拒否や失敗した要求は状態を変えない。

[AWS Firewall Manager](../aws-firewall-manager.md) は、デフォルト管理者アカウント、Shield Advanced ポリシー、その準拠状況を扱う。管理者はローカルの AWS Organizations に組織があるときだけ設定でき、対象はローカルの呼び出し元が属する唯一のアカウントである管理アカウント `000000000000` に限る。関連付けは作成時の組織に結び付き、組織が削除されると無効として読み取られ、後の組織には引き継がれない。ポリシーは `SHIELD_ADVANCED` 型で、リソースタイプはシミュレーター自身のストアにある Application Load Balancer と CloudFront ディストリビューションだけとし、それ以外のポリシー型、リソースタグ、OU による範囲指定、web ACL に関する設定は保存前に拒否する。`RemediationEnabled` が true の PutPolicy は、ポリシーを保存する同じトランザクションで、保護のない対象リソースへ Shield Advanced の保護を作成する。バックグラウンド処理はなく、後から作成されたリソースは次の PutPolicy まで非準拠として報告される。準拠状況は保存せず、読み取りのたびにエンジンの時計、ローカルのリソース、Shield の保護とサブスクリプションから評価する。web ACL の作成と関連付け、AWS Config、メンバーアカウントへの適用、管理スコープ、違反の詳細、通知チャネルは扱わない。AWS が管理アカウントを管理者として拒否するかどうかなど、公式資料で確認できなかった点は文書に明記している。

[AWS CodeStar Notifications](../aws-codestar-notifications.md) は、CodeCommit のブランチ更新と配信待ち記録を同じチームの SQLite トランザクションに保存する。ワーカーは SNS トピックのサービスポリシーとルール作成者の現在のキュー権限を確認し、SNS 配信記録、SQS メッセージ、重複防止記録をまとめて確定する。再起動後は未配信の記録から再開する。Cloudscape と Scalar は同じ公開 REST JSON 操作を使用し、コンソールは書き込み後にルールの保存内容を再取得する。

[AWS Support の練習用ケース](../aws-support.md)は、チームの SQLite にメッセージ、解決状態、添付ファイルを保存する。参加者は通常のローカル認証を使い、7つの AWS JSON 操作ごとに IAM 権限を評価する。作成時に指定された AMS Advanced のインシデント分類はケースと同じトランザクションで保存し、過去のケースには補完しない。AWS やメールへの外部送信は行わない。
[AWS Migration Hub](../aws-migration-hub.md) はチームの S3 オブジェクトを Discovery の認可済み SQLite トランザクションで読み、実際の CSV からサーバー、アプリケーション、所属を登録する。移行タスクとその履歴はストリームが所有し、インポートの削除は参照元のアプリ報告とサーバー関連付けを同じトランザクションで消す。

[AWS Application Discovery Service](../aws-application-discovery.md) の演習用コレクターは、オペレーターが `--discovery-cloud-map-service` で `us-east-1` の実在する Cloud Map HTTP サービス1件の ID を指定した起動でだけ動く。ID は生成されるため、存在したことのないサービスは後から現れず、起動を止める。以前の起動で受け付けたサービスを参加者が削除していた場合は起動し、エージェントを `UNHEALTHY`・`STOPPED` と報告する。ワーカーは毎秒、同じチームの SQLite で指示を受け取り、登録インスタンスが宣言した名前とアドレスを読む。指示の受信、採取したサーバー、エージェントの状態は1つのトランザクションで確定し、失敗した採取は何も残さず `UNHEALTHY` になる。指示はサービス ID の行が持つので、作り直したサービスや別のサービスには移らない。AWS Discovery Agent のプロトコル、ホスト探索、外部接続は持たない。

[AWS Cloud Control API](../aws-cloud-control.md) は、チームごとの SQLite に申請者・リージョン・要求と結果を保持する。作成・変更・削除を受け付けた後、ワーカーは申請者の現在の権限と CloudFormation スタックの所有権を確認し、ネイティブ SSM パラメータの変更と最終状態を同じトランザクションで確定する。再起動後は保留要求の処理を再開する。

[AWS Cloud9](../aws-cloud9.md) の環境と共有メンバーは同じチームの SQLite に保存する。招待時はローカル STS の発行済みセッション ARN と現在の IAM ロール ID を照合し、所有者とメンバーの一意 ID を保持する。所属操作の認可対象は環境 ARN で、環境の削除は所属も同じトランザクションで削除する。

[AWS CodeCommit](../aws-codecommit.md) は、チーム別の SQLite にリポジトリごとの Git オブジェクトとブランチを保存する。ファイル更新では、親コミットの照合、オブジェクトの追加、ブランチ先端と既定ブランチの更新を同じトランザクションで行う。Go の実装が Git オブジェクトを直接符号化する。Cloudscape は選択したリポジトリの API でコミットを読み、表示時のブランチ先端を親に指定して更新する。書き込みの応答を失ったときは、利用者が対象ブランチを再取得するまで次の書き込みを保留する。

`cmd/simulator`はCLI、numeric loopback listener、token-file、shutdownを所有する。`internal/server`は埋込Cloudscape/Scalar、local token境界、能力表、identity control APIを提供する。`internal/provider`はprovider dispatch、`internal/core`はprovider中立のSQLite object stateと限定identity-policy評価。`internal/aws`はS3 REST/XML、SSM JSON 1.1、CloudFormation Query/XMLとAWS所有テーブルを持つ。

HTTP に載らないプロトコルは、リソースごとの[ローカルポート](../local-ports.md)で受ける（`internal/aws/catalog/ports.go`）。待ち受けの住所は `127.0.0.1` の 1 か所だけにあり、設定では変えられない。ポートは、認証のある単独起動でだけ開く。`--allow-remote`、`--unsafe-no-auth`、Battle では開かず、エンドポイントも返さない。サービスは、接続できるリソースの一覧と、サインインから先のプロトコルだけを持つ。待ち受け、TLS、接続数の上限、サインインの期限、リソースの削除に合わせた切断は共通の部分が受け持つ。ポート専用のパスワードは作らず、保存もしない。NFS のようにサインインのないプロトコルでは、リソースごとの推測できないパスで接続を限る。それ以外のクライアントは、アクセストークン、アクセスキー、SigV4 の署名のどれかでサインインし、資格情報と IAM のアクションをコマンドごとに確かめ直す。TLS の認証局は起動のたびに作り、名前の制約で `127.0.0.1` と `localhost` 以外には署名できない。

`core.Store` はインメモリ起動時に専用の SQLite データベースを所有する。要求の取り消しで接続が入れ替わっても、コミット済みのプロバイダーのテーブルと行を次の接続から参照できる。未コミットの書き込みはロールバックされ、メモリ上のデータベースはストアを閉じた時点で解放される。メモリとファイルのどちらでも、接続ごとに外部キー制約と 5 秒のロック待機時間を設定する。

KMS のグラントはリージョン内の具体的なキーと IAM ロールの世代 ID を SQLite に保存する。署名済み STS セッションの `DescribeKey` が、その世代・ロールポリシー・グラントの実際の状態を検証する。失効したグラントによる読み取りは拒否する。 [KMS の範囲](../kms.md#grants-for-a-local-iam-role)

KMS の削除予約は SQLite に UTC の期限を保存する。期限前の取り消しはキーを Disabled に戻す。次のプロセス起動または KMS 操作時に、期限を過ぎたキーと残存するエイリアスおよびグラントを同じトランザクションで削除する。 [削除予約](../kms.md#scheduled-key-deletion)

SES v2 の `TestRenderEmailTemplate` は、リージョン内の保存済みテンプレートを `ses:TestRenderEmailTemplate` とその ARN で認可して読み、件名と text/plain・text/html 本文を含む MIME を返す。`TemplateData` は文字列値を持つ JSON オブジェクトを文字列として送る。置換は英字または下線で始まる英数字・下線の単純な `{{name}}` に限り、HTML をエスケープせず一度だけ適用する。見つからない値、重複キー、未対応の構文、件名の制御文字、256 KiB を超える MIME は `BadRequestException` で拒否する。送信・配信・追跡や AWS の秒間呼び出し制限はシミュレートしない。 [公式 API](https://docs.aws.amazon.com/ses/latest/APIReference-V2/API_TestRenderEmailTemplate.html)・[置換の仕様](https://docs.aws.amazon.com/ses/latest/dg/send-personalized-email-advanced.html)・[IAM の対象リソース](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonsimpleemailservicev2.html)

SES v2 のドメイン確認では、リージョン別の identity に物理ゾーン ID と 3 個のトークンを保存する。Get と List は同一 SQLite トランザクションで Route 53 のゾーンと CNAME を再読する。レコードの欠落や同名ゾーンの再作成で以前の確認結果を失効させる。[ドメイン確認の操作と制約](../ses-domain-identities.md)

SES v2 の `SendEmail` は送信者と参照テンプレートの権限を一回のポリシー評価基準で確認し、同じ SQLite トランザクションで DNS 所有権、テンプレート、受理記録、ローカル受信箱を処理する。受理 ID は実際に保存された要求を指す。存在しないローカル宛先の受信拒否を保存し、本文を配達済みとして返さない。チームの operator は受理記録と受信した MIME を参照し、個別に削除できる。[ローカル受信箱](../ses-domain-identities.md#send-and-inspect-a-local-message)

Coreは問題ID/採点を知らない。SSM・stack/ownershipのschemaはAWS layerがcoreの共有DBを使用して初期化する。CFNはcompileで全リソースと参照を検証後、stack、ownership claim、parameter、identity、S3 bucket/config/tagsを単一transactionで作成。削除でも同一transaction。手動削除されたparameterのclaimを残し、他stackが再取得して旧stackのcleanupで消される事故を防ぐ。role/bucket namespaceはglobal、SSM/stackはregion別、Lambda claimはlambda:<region>。

Lambda定義/ZIP/region/role/environment/revisionはAWS layerのprovider-owned SQLite tableに保存する。native APIのIAM・PassRoleを評価した後、provider-neutralなinternal/workload/pythonへコード/event/contextと明示したbounded capability・固定module FSを渡す。固定CPython/WASI・選択stdlib・原文rightsを埋め込み、よく使うstdlibはprocessごとに1回、同じinterpreterでbytecodeにして読み取り専用で渡す。host filesystem/environment/process/socketは渡さない。guest memory/時間/出力量/同時実行を制限する。限定inline Lambda CFNを同じ保存処理へ接続する。関数内SDKは保存role/regionに固定したnative SSM/S3 subsetのみ。問題固有のhandlerや任意HTTP proxyはない。[制限](../lambda.md)。

`internal/inference`はprovider中立の有界テキスト生成を持つ。cloud protocol、IAM、問題ID、採点を知らない。AWS layerのBedrock Runtimeが`bedrock:InvokeModel`を評価し、Anthropic Messages/Converseの本文を厳密に検証してから、operatorが対応付けたbackend model名だけを渡す。Ollama adapterは設定されたnumeric loopback `host:port`だけへproxy・redirect・名前解決なしで接続し、同時実行・期限・入出力サイズを制限する。無効・未対応付け・停止中のbackendは明示エラーで、別backendや合成応答へ切り替えない。promptと応答はSQLite・logへ保存しない。Apple Foundation Modelsは任意の別ビルドSwift helper（Apple silicon/macOS 27+）をoperatorが絶対pathで指定した場合だけ使用する。標準Go buildはhelper/Swiftに依存しない。availability失敗やtoken上限で終了を確認できない応答は明示エラーとする。[範囲](../bedrock-runtime.md)。Bedrock の ListFoundationModels は認可後に設定済みの `local.<name>` の ID とリクエストリージョンの ARN を返す。GetFoundationModel は個別の ARN に対して認可する。モデルの一覧と詳細は SDK、Console、Scalar で共有し、モデルの存在確認や推論のためにバックエンドへ接続しない。Claude Platform on AWS の `POST /v1/messages` は Bedrock Runtime とは別の推論の入口で、`aws-external-anthropic:CreateInference` を評価し、operator が `--claude-platform-model` で対応付けた Claude のモデル ID だけを、Bedrock Runtime と同じ backend・同時実行数・期限で処理する。`bedrock:InvokeModel` の Deny はこの入口に効かない。起動時の表示、モデルの `display_name`、応答ヘッダー `X-Simulator-Inference` が、手元のモデルが答えたことを示す。 Rust版では `aws-bedrock-runtime` と `aws-claude-platform` の別サービスで既存の明示的なローカルモデル設定を共用し、既定無効・クラウドへのフォールバックなしを維持する。

Consoleは公式Cloudscape/Reactを開発時にbundleし、fonts/assets/licensesを埋め込む。独自模倣CSSではない。UI/SDK/Scalarはいずれも実HTTPを通り同一SQLite状態を使う。AWSのREST形式の参照は、署名のない要求の宛先を決める`X-Simulator-Service`と、同じパスの操作を分ける固定の問い合わせ値を、必須の既定値として埋める。AWS、Google Cloud、Azureの各カタログのOpenAPI文書は生成ファイルとして持たず、動作中のエンジンから最初の読み取り時に作る。実行時Node/npm、CDN、クラウドproxy不要。UIは実AWS全機能と同一ではない。[比較](../console.md)。

API Gateway REST の外部入口と Lambda 内の HTTP 呼び出しは、同じデプロイ済みルートを選ぶ。末尾の `/` は選択時のセグメント数に含めず、`{proxy+}` のように残りのパスを受け取る変数にだけ、元の個数のまま渡す。`/files/{id}` に対する `/files/42/` の `id` は `42`、`/files/{rest+}` に対する `/files/a/b/` の `rest` は `a/b/` になる。[REST イベントの仕様](../apigateway.md#rest-proxy-paths)。

[Lambda の関数 URL](../lambda.md#関数url)は、関数の行を外部キーで参照する SQLite の1行である。関数を消すと URL も消える。AWS と同じ形の URL を返すが、応答するのはシミュレーター自身のポートの `/_lambda-url/{region}/{id}/` だけで、通常のローカル認証も要る。URL、resource policy、関数、実行ロールを確かめてから、他のローカルのサービスと同じ処理で関数を実行する。resource policy の `Principal: "*"` は、関数 URL に限った2つの許可だけを受け付ける。署名を検証しない `AWS_IAM` は、認可を装わないように作成時に拒否する。

[API Gateway REST のステージ画面](../apigateway.md#console-and-evidence)は、選択中ステージに保存されたデプロイメント ID だけを既存の `GetDeployment` で読み、説明と作成日時を表示する。ステージとデプロイメントは選択リージョンと演習 ID で別々に既存の IAM 判定を通す。後者を読み取れなくても元のステージと呼び出し操作は残り、古い画面の応答を表示しない。デプロイメントの変更、履歴、実行経路は追加しない。

[AWS Auto Scaling Plans のコンソール](../autoscaling-plans.md)は選択リージョンの共有 JSON API でプランを作成し、既存の DynamoDB テーブルに対する読み込みまたは書き込みの容量範囲を更新する。プラン状態は Scaling Plans から、実際の両方の容量は DynamoDB DescribeTable から読み戻す。プランの削除後もテーブルと容量は維持される。

Application Auto Scaling はリージョン・実在する DynamoDB TableId・読み書きそれぞれの dimension を束縛し、既存の Auto Scaling Plans と所有競合を検査する。カスタム CloudWatch 指標の確定した分平均や永続 UTC 予定が条件を満たしたとき、対象の容量と活動を同じ SQLite transaction に確定する。 [対応10操作とIAM](../aws-application-auto-scaling.md)

CloudFront の [ローカル distribution](../cloudfront-local-content.md) は、同じ SQLite の保存済み S3 オブジェクトだけを読み、DefaultTTL に従う有界キャッシュと native invalidation を提供する。専用の simulator GET/HEAD は、キャッシュの hit を含めて一つの新しい policy snapshot から distribution と S3 オブジェクトの権限を確認する。Cloudscape は native の一覧・詳細・ローカルデータの安全なダウンロード・無効化を同じ状態に対して行う。本文は実行せず、古いスコープの応答を破棄する。不確定な無効化は同じ caller reference と paths の明示的な再送だけで確認する。外部 origin・DNS・VPC Origin の通信、CDN edge、distribution の CloudFormation は追加しない。

SSM の [SecureString](../ssm-parameters.md#securestring) は `--ssm-key-file` で有効にする。CLI がチームごとに専用鍵を管理し、AWS プロバイダーが SQLite の書き込み時に値を暗号化する。リージョン、名前、バージョンを認証付き暗号の追加データに含める。読み出しは既存の IAM 検査後、`WithDecryption` が指定された場合だけ復号する。`--aws-sdk-dir` に出力する一時 TLS 証明書と SDK のオペレーター設定はリスナーの終了時に削除する。永続鍵は再起動後も同じものを使う。

SSM の [ドキュメント履歴](../ssm-documents.md) はリージョンとドキュメント名で検索し、1 回の SQLite 読み取りで番号順のスナップショットを返す。ページごとに IAM を評価し、続きは対象・呼出者・スナップショットに結び付く。一覧に定義本文は含めず、Console の本文比較には別の `GetDocument` 権限が必要。詳細タブは選択中のリージョンとドキュメント ARN に対する既存の `DescribeDocument` でデフォルト版のメタデータだけを読み、選択版の本文比較とは独立する。どちらもドキュメントは実行しない。

[カスタムインベントリ](../ssm-custom-inventory.md) は、実行中の管理対象インスタンスと元のスタックに結び付けて保存する。専用のコンソールセッションは元のロールとインスタンスの世代を毎回確認し、SDK と同じスナップショットを読み書きする。 スタック削除時のデータ消去は、所有権を再検証した削除トランザクションの確定と同時に行う。物理停止後に削除が拒否された場合はデータを保持するが、管理対象インスタンスを利用可能とはしない。

SNS の `SetTopicAttributes` は Standard トピックに、CodeStar Notifications、End User Messaging Social、End User Messaging SMS の発行だけを許可・拒否できるポリシーを保存する。取得時はトピックとポリシー、購読数を同じ SQLite スナップショットから読み取る。ポリシーの物理識別子は同じトピックの更新では保持し、削除後に同名で作り直すと新しくなる。[SNS ポリシー](../sns.md#codestar-notifications-topic-policies)。

SNS の HTTP/HTTPS コンソールは native Query を呼び出し、通知先 URL をローカル SQLite に記録するだけで外部に接続しない。購読属性を読む際は ARN から親トピックを特定して IAM を先に評価し、購読と親の存在およびリージョンの一致を同じ読み取りで確認する。専用 Scalar は us-east-1 固定で通常のログインセッションを使い、コンソールの演習用 ID 選択を引き継がない。[対応範囲](../sns.md)。

[Standard トピックのコンソール作成](../sns.md#standard-topics-in-the-console)は、選択中のリージョンと演習 ID で既存の `CreateTopic` を呼び、返された ARN を `GetTopicAttributes` で読み直す。保存済み設定の確認は作成要求の受理と区別し、再確認で作成を再送しない。画面やリージョンを離れた後に届く応答は表示せず、受理済みの保存を取り消さない。作成と読み取りは別々に既存の IAM 判定を通し、FIFO、暗号化、タグ、ポリシー編集、配信はこの作成画面では扱わない。

AWS Organizations は各チームの SQLite に組織・OU・メンバー口座の世代、所属の時系列、SCP と割り当てを保持する。非同期の作成申請は同じファイルの再起動で回復し、作成結果と最初の所属を一括確定する。メンバーとして登録した演習主体の読み取りは IAM と root・OU・口座の実 SCP で判定する。[対象25操作と上限](../aws-organizations.md)

Service Quotas の5つの読み取りは、B2B Data Interchange の Profiles に限定する。公開デフォルト5と `CreateProfile` が実際に強制する総容量を区別し、使用済みの数を上限から差し引かない。`GetServiceQuota` は対象クォータ ARN、それ以外の4操作は各 action の Resource `*` を必要とする。実在するローカルの上限定義がなければ適用値を捏造しない。[対応リージョン・空の一覧・未対応範囲](../aws-catalog.md#b2b-data-interchange-profile-quota)

上限引き上げ要求はチームの SQLite に保存し、リージョン別に ID と履歴を照会できる。`SupportCaseAllowed=false` は `NOT_APPROVED`、省略または true は `PENDING` として保存する。要求を受け付けた後も B2BI の適用上限は同じ値を返す。ローカルの要求に外部サポートケースの発行や自動承認の処理はない。

Cloudscape は選択中のリージョンと演習用 ID で要求を送信する。応答を受け取れなかった場合は、同じクォータの履歴を再取得できる。専用 Scalar はログイン中の ID と `us-east-1` を使い、利用者が選んだ操作と本文をそのまま送信する。

AWS Resource Groups のタグクエリは、同じリージョンの ECR repository の ARN とタグをカタログの SQLite から読み取る。グループ ARN と依存する読み取り権限の認可後、保存済みクエリとリポジトリを同じスナップショットで照合する。管理画面のグループ詳細はネイティブ API から保存済みクエリとメンバーのページを取得し、タグ条件の編集も同じ API に送る。

`CreateGroup` と `ListGroups` はリソースを指定できないため、ポリシーの `Resource` には `"*"` が必要になる。グループ ARN や `group/*` のみを許可する既存ポリシーでは、この2操作は拒否される。名前を指定する操作は対象グループの ARN を照合し、対応する11操作すべてで IAM 拒否を HTTP 403 の `ForbiddenException` として返す。通常グループとタグクエリグループの `Group` 応答はアプリケーショングループ用の `ApplicationTag` を省略し、利用者のタグは `GetTags` で取得できる。[対象と制限](../aws-catalog.md#ecr-repository-group-membership)

AWS カタログの書き込みトランザクションは、要求のコンテキストに結ぶ。確定の前にクライアントが切断するか期限が過ぎると、変更を取り消す。すでに SQLite の外で進んだ作業の結果は、クライアントがいなくても記録する。対象は、このバイナリが動かしていた PostgreSQL を止めた直後の RDS インスタンスの変更と、先のトランザクションで受け付けた Service Catalog のプロビジョニングと終了、CodeBuild ワーカーの結果である。取り消した書き込みの応答は HTTP 500 なので、CloudTrail のイベント履歴には残らない。

AWS カタログの AppFlow は S3 間のフロー設定を保持し、`OnDemand` のフローだけを同期的に 1 回実行できる。[トリガー設定](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_TriggerConfig.html)に従い、`CreateFlow` と `UpdateFlow` は、`OnDemand` に付けたスケジュール設定と、実行間隔の式がない（空白のみも含む）`Scheduled` の定義を `ValidationException` で拒否する。検証は保存前に行うため、拒否された要求で既存の設定は変わらない。`StartFlow` は `OnDemand` のフローだけを、同じリージョンのローカル S3 バケット間で 1 回、同期的に 1 トランザクションとして実行する。実行できるのは、`Map_all` タスク 1 つ、等しい CSV または JSON の入出力形式を明示した定義だけで、それ以外は `ConflictException` で拒否し、何も変更しない。送信元プレフィックス以下の現行オブジェクトを、最大 100 個・16 MiB まで、バイト単位でそのままコピーし、ネイティブ S3 のバージョニングと容量規則に従って書き込む。呼び出し元には `appflow:StartFlow` に加えて、送信元バケットへの `s3:ListBucket`、各送信元オブジェクトへの `s3:GetObject`、各書き込み先キーへの `s3:PutObject` を要求する（シミュレーター独自の規則）。実行記録はフローごとに新しい 100 件を SQLite に保持し、フローの削除で消える。`DescribeFlowExecutionRecords` は新しい順に返し、`clientToken` の再送は、AWS の API リファレンスが定める 8 時間は新しい実行を作らず、`UpdateFlow` の `clientToken` も同じ 8 時間は 1 回だけ適用する。ネイティブ S3 の容量が尽きた場合は `ServiceQuotaExceededException` でロールバックする。スケジューラ、`StopFlow`、`CancelFlowExecutions`、レコード単位の変換は実装せず、HTTP 501 を返す。コネクタープロファイルは設定としてだけ保存する。`connectorProfileCredentials` は形を検証してから捨て、保存も返却も使用もしない。`clientToken` の照合用のハッシュにも含めない。外部には接続せず、フローからも使えない。Redshift のプロファイルでは、`roleArn` と `dataApiRoleArn` への `iam:PassRole` を要求する。[実装範囲](../aws-appflow.md)

AWS IoT FleetWise は、シグナルカタログ、車両モデル、デコーダーマニフェスト、車両、フリート、キャンペーンをリージョンごとにカタログの SQLite に保存し、相互の参照を同じトランザクションで検証する。車両の作成には、`ACTIVE` の車両モデルと、そのモデルのセンサーとアクチュエーターをすべてデコードする `ACTIVE` のデコーダーマニフェストが必要になる。既定の `CreateIotThing` では、同名の AWS IoT のモノを同じトランザクションで作成する。作成と `UpdateVehicle` は、サービス認可リファレンスに従い、操作対象の ARN に加えて、要求が参照するリソース（シグナルカタログ、車両モデル、デコーダーマニフェスト、キャンペーンの対象の車両またはフリート）の ARN でも同じアクションを認可する。キャンペーンは `WAITING_FOR_APPROVAL` で作られ、`UpdateCampaign` の `APPROVE`、`SUSPEND`、`RESUME` で状態が移る。それ以外の遷移は `ValidationException` で拒否する。IAM 拒否は API リファレンスの Errors に従い HTTP 400 の `AccessDeniedException` で返す。公式 API にはテレメトリーの取り込み操作がなく、AWS では車両の Edge Agent が MQTT で送る。シミュレーターには車両が接続しないため、代わりに運用者だけが使える制御 `POST /_simulator/v1/iotfleetwise/telemetry` で、1 台の車両のデコード済みサンプルを渡す。`RUNNING` のキャンペーンは、対象のシグナル、収集スキーム、開始時刻と有効期限に従ってサンプルを集め、同じトランザクションで、キャンペーンの配信先であるローカルの S3（JSON だけ）または Timestream（実行ロールの権限で）に書き込む。収集できない、または配信できない理由は応答で返す。運用者用の制御は `internal/server/operator_control.go` の一か所で宣言し、管理者以外を拒否する。新規顧客の受付は終了しているが終了日の告知はないため、既存の顧客として応答する。[実装範囲](../aws-iot-fleetwise.md)

AWS Budgets は USAGE・MONTHLY・Bytes の予算を作成・更新するときに、チームの S3 の現行オブジェクトから実サイズを測定する。予算権限と各バケットの一覧権限を確認し、実測値、しきい値の状態、当月の通知記録、手動提案の承認待ち履歴を同じ SQLite トランザクションで保存する。各提案は実在の IAM ロール・ポリシーの世代と結び付き、審査中の提案による権限変更や外部への送信は行わない。[予算の操作と制限](../aws-budgets.md)

Amazon MSK のカスタム設定は、リージョンごとにカタログの SQLite に保存する。設定の作成時刻、説明、Kafka バージョンとリビジョン1のプロパティを一つのレコードに収め、リビジョンの取得時だけ元のバイト列を返す。クラスター作成時は同じアカウント・リージョンの互換設定を参照できる。クラスター・参照設定の作成権限とタグ付き作成のタグ権限は、同じ時点の呼出元ポリシーで照合する。作成・削除は要求の取消・期限切れを SQLite トランザクションに伝える。関連付けを保存するトランザクションで設定を再確認し、参照元のクラスターが残る間は設定を削除できない。MSK の API リファレンスは `X-Simulator-Service: kafka` とログイン Cookie を使い、SDK と同じローカル状態を参照する。設定の更新とブローカーでの適用は対象外。[MSK の操作と制限](../aws-catalog.md#msk-custom-configurations)

AWS Batch のジョブキューは、先頭ジョブのタイムアウト設定のみを保存する。設定できる時間は 600～86,400 秒で、コンテナ系では `CANCEL`、SageMaker Training では `TERMINATE` を受け付ける。更新時は変更後のキュー種別とアクションの組み合わせを検証し、拒否された要求で既存設定は変わらない。このタイマーによるジョブの終了処理は実装しない。
スケジューリングポリシーの削除時は、同じトランザクションで保存済みジョブキューからの参照を調べる。使用中ならキュー名は返さずに拒否し、保存状態を変えない。
FIFO キューに公平配分ポリシーを後から追加する更新は、現在の保存状態を同じトランザクションで確認して拒否する。ほかの更新項目も保存しない。
ジョブキューの削除は、認可時と同じ世代の保存状態が `DISABLED` であることを削除のトランザクションで確認する。有効なキューは `ClientException`（HTTP 400）で拒否し、設定や参照先は変更しない。
コンピューティング環境の削除時も、同じトランザクションで保存状態と同一リージョンの全キューの参照を確認する。環境を無効化し、キューから名前または ARN による参照をすべて外すまで、削除は `ClientException`（HTTP 400）で失敗する。
ジョブ定義は、EC2 または Fargate の単一コンテナ向けに、イメージ名（タグは任意）、CPU・メモリ、コマンド、環境変数、実行ロール、パラメーター、再試行、タイムアウトを保存する。シークレット、ジョブロール、ボリューム、登録時のタグなどは項目名を示して拒否する。登録は定義名の ARN で認可し、名前ごとの採番と保存を同じトランザクションで行う。無効化はリビジョン ARN 単位の認可と世代チェックで `INACTIVE` に変え、読み戻しと採番のため残す。リージョンごとに50リビジョン（無効化済みを含む）のローカル上限があり、自動削除はしない。
ジョブは、キューを親とするカタログの行として、受け付けたトランザクションで保存する。未完了の仕事は行の状態だけが示すため、再起動後も続きから処理する。バックグラウンドのワーカーが依存関係、キューの優先度、コンピューティング環境の順にジョブを一つずつ配置し、トランザクションを開かずに Lambda と同じ CPython/WASI で実行する。実行できるのは、公式の `python:3.12` イメージと `python3 -c` のコマンドを持つ Fargate のジョブだけになる。それ以外のイメージやコマンドは試行なしの `FAILED`、使える環境がないジョブは理由付きの `RUNNABLE` にする。サブネットとセキュリティグループを持つマネージドの Fargate 環境だけを `VALID` とし、EC2・EKS・アンマネージドの環境は `CREATING` のまま理由を返す。出力は、ジョブの実行ロールの権限で既存の CloudWatch Logs のストアに書く。Python のソースをプログラムとして動かす部分は `internal/workload/python` に置き、Google Cloud Batch と共用する。イメージの取得とコンテナの実行は実装しない。[実装範囲](../aws-batch.md)
AWS カタログコンソールのジョブ定義の登録画面では、入力した Python プログラムを実行する Fargate の定義、または名前、イメージ名、vCPU 数、メモリ (MiB) だけを保存する EC2 の定義を作る。ジョブキューの作成画面と一覧画面では、`ENABLED` かつ `VALID` のコンピューティング環境を最大 3 つ選んで順序を決め、CreateJobQueue または UpdateJobQueue で保存する。詳細表示・再取得・登録解除は保存済みの正確なリビジョン ARN を使い、登録解除後も INACTIVE として一覧に残す。SDK・API リファレンスと同じ Batch API を利用し、物理削除は提供しない。

[Cognito User Pools](cognito-user-pools.md) は、検証済みのローカル SigV4 でプールの作成・参照・一覧・削除と、既存プール内のグループの作成・参照・更新・一覧・削除を扱う。グループ管理の各操作は親プールの ARN で認可し、説明と優先順位を保存する。管理者はユーザーを作成・取得・削除し、既存グループへ追加・解除できる。ユーザーとグループの両方から同じ所属を取得できる。グループへの IAM ロール割当は対象外。ユーザーが公開アプリクライアントで登録し、管理者が確認すると、パスワードでログインできる。チームの SQLite に保存したプール別署名鍵を使い、アクセス・ID トークンを発行する。更新と失効はログインごとに管理する。チームにログインした参加者は、コンソールの Amazon Cognito と同じデータを参照する Scalar 画面から、登録、ログイン、現在の利用者の確認、更新、失効を実行できる。

`--cognito-local-federation-config` を明示した認証付き数値ループバック環境では、[テスト用 SAML IdP の設定作成・参照と、公開アプリクライアントの設定作成・参照・更新](cognito-federation-configuration.md)も可能。作成時にプロバイダー一覧を明示的に空配列にすると、ログインできない状態でクライアント ID を払い出す。同じプールに署名付き API 操作で IdP を登録し、既存の名前・コールバック・スコープを変えずに更新で紐づける。IdP の更新 API は有効な同一設定の再保存のみを受理し、書き込みや信頼の更新は行わない。IdP 起点のログインは無効。署名・スコープ・IAM は既定操作と同じ境界で検証する。この設定モードだけでは実 IdP との通信、SAML ログイン、トークン発行、コンソール、Scalar は有効にしない。

SimpleDB の `PutAttributes` と `DeleteAttributes` は AWS SDK の標準形式の `Expected` 条件を 1 件だけ受け付ける。属性の単一値との比較、または属性が存在しないことの確認を更新と同じ SQLite トランザクションで行う。条件を満たさない場合は他の属性も変更しない。削除は、値を指定すると一致する値だけ、属性名だけならその属性、属性の指定がなければ項目全体が対象となる。最後の属性を削除すると項目も消える。無条件の削除は何度実行してもよい。番号付きの条件形式とバッチ操作には対応しない。[ネイティブ `Select`](../simpledb-select.md) は同じ SQLite の項目を読み取り、限定した述語とページ送りを提供する。コンソールの項目名検索とAPIリファレンスの読み取り例も同じ操作を使う。新しい値の組が追加されるときは同じ書き込みトランザクションで最大256組を検証し、超過時は他の属性も変更しない。[既存超過データの扱い](../simpledb-item-limits.md)。

[SimpleDB コンソール](../simpledb-console.md)は既存の認可とローカル Query API を使い、選択したドメインで既知の項目を読み取って、1属性だけを条件付きで置換する。書き込みの成功応答を受けてから属性を読み直す。単一値の属性については、表示された値との一致を条件に削除でき、最後の属性を削除すると項目も消える。項目名検索はドメイン内の全件または属性値の完全一致を25件ずつ取得する。カーソルは元の検索と認証スコープに対応し、各ページの権限を個別に判定する。ドメインの削除はコンソールでは扱わない。API Reference の `CreateDomain` は、同じ認可と既存の Query API でローカルの練習用ドメインを作る。消去は SDK の `DeleteDomain` を使う。

Redshift の `DescribeTags` は既存のローカル ARN 1件に限り、同じ認可でタグのキーと値を読む。全体検索や SQL は扱わない。

別サブコマンド `local-sso` は、同じ Go バイナリの中で使い捨ての Entra SAML IdP、
Cognito 受信側とサンプルアプリを別々の数値ループバック HTTPS オリジンで動かす。
SQLite、テスト用 ID、署名鍵、ブラウザー用 CA は各実行で生成する。
管理操作は既存の署名済み SDK 境界を通し、準備専用の管理リスナーは準備完了を表示する前に閉じる。
Cognito の SAML POST は同じオリジンで完了し、検証済みアプリのコールバックへ別のナビゲーションで進む。
サンプルの成功は通常の Console の認証、実 AWS・Microsoft のアカウント、Azure OAuth/Graph/ARM を有効にしない。
Entra の SAML コンポーネントは Cognito に依存しないが、別 SP は明示的に登録する必要がある。
1 回の起動で生成する合成アカウントは 1 件。登録先の SP に発行する署名付き SAML アサーションには、
テナント ID とオブジェクト ID から作った配送不能な `.invalid` アドレスを常に含める。再起動するとアドレスも変わる。
Cognito の ID トークンにメールを載せるのは、属性マッピングを設定し、クライアントが `email` スコープを要求したときだけ。
`email_verified` は発行せず、サンプルアプリは引き続き `openid` のみを要求する。
[起動手順と制約](../local-sso.md)と[属性マッピング](../azure-entra-local-saml.md#using-the-synthetic-email-in-a-local-cognito-client)。
別アプリを検証する場合は、単一の固定 HTTPS ループバック callback を明示登録する。
この構成では内蔵アプリを起動せず、外部アプリへの接続や検証の代行もしない。

[`entra-graph`](../azure-entra-graph.md) は専用 CA と有効期限のある管理権限を持つ合成ディレクトリを提供する。起動直後は空の状態とする。登録操作は管理 API、クライアント資格情報によるトークン取得、アプリの照会を順に行う。単独の Graph コマンドと SAML コマンドは独立したディレクトリを使う。
`entra-graph serve --saml` を明示した場合、同じプロセス内で運営者が指定したサービスプリンシパルに対し、対話型の IdP を一つ起動する。Graph と IdP は個別の HTTPS リスナーと CA を持つ。署名鍵はディレクトリ側に保持し、IdP は対象リソースに限定した署名機能を使う。SP の公開鍵と応答先は運営者が別途登録する。どちらかの起動や稼働が失敗した場合、両方を停止する。

`entra-graph serve --saml-applications` を明示した場合、ディレクトリ内のすべての非ギャラリーアプリが、Graph で設定するだけで SAML サインインに使える。`--saml` とは同時に指定できない。IdP は Graph と同じリスナーで応答し、自分では登録を持たない。要求の Issuer と `identifierUris` が一致するアプリを探し、登録済みの応答先にだけ、そのアプリが選んだ証明書で署名して応答する。

設定は要求を受けたときと、コードを受け取ったときの 2 回読む。このため、割り当ての取り消しや証明書の切り替えは次のサインインから効く。1 回の判定には、同じ時点の設定だけを使う。コードを受け取ったときに、要求から決まるアプリ、応答先、ブラウザーを戻すアドレスのどれかが最初と違えば、403 で拒否する。要求の署名は検証せず、検証済みとしても扱わない。これは、検証用証明書を必須にしていない Entra と同じである。

NameID の値は、要求の形式とアプリのポリシーで決める。永続の形式では、ユーザーとアプリの組ごとに固定の値を返し、別のアプリには別の値を返す。`objectid` を NameID に使うポリシーがあるアプリには、オブジェクト ID を返す。一時的な形式では毎回新しい値を返し、メールアドレスの形式とこのポリシーの組み合わせは拒否する。

ブラウザーのセッションは持たず、サインインのたびにコードを求め、使ったコードは置き換える。フォームは、開いてから有効だったコードをどれも受け付ける。次のコードをファイルに書けないときは、書けるようになるまで新しいフォームを開かない。サインアウトの要求はディレクトリの画面で終わり、`LogoutResponse` は返さない。
ブラウザーを戻す先は、ディレクトリ自身を除く `https://127.0.0.1` に限る。公開ホスト名の応答先を登録したアプリを手元で動かす場合は、`--local-reply` で公開ホスト名と手元のアドレスを対応付ける。
起動スクリプトが使うアドレス、合成ユーザー、TLS のピンは標準出力の 2 行目と `saml.json` に出す。ログインコードは所有者だけが読めるファイルに置き、標準出力、URL、`saml.json` には出さない。

同じディレクトリの合成ユーザーを検索するには、クライアントに `User.Read.All` を明示的に付与する。
`GET /v1.0/users` は発行時にこの権限を持つ有効なアプリトークンを検査する。
Graph と SAML は同じテナント ID とオブジェクト ID からメールアドレスを生成する。
検索条件にはメールアドレスと `proxyAddresses` を使える。`proxyAddresses` は `$select` で指定したときだけ返す。
検索によってアプリの利用権限や SAML セッションは作成されない。
`POST /v1.0/invitations` は、発行時に `User.Invite.All` を持つアプリトークンだけを受け付け、招待を必ず拒否する。既存の利用者にはオブジェクト ID を含む理由を返し、ゲストの作成とメールの送信は行わない。登録コマンドの `--user-permission` は、`User.Read.All` と `User.Invite.All` を 1 回ずつ指定できる。
運営者は `create-saml-application` と `assign-saml-user` を別々に明示する。両コマンドはディレクトリのテナント ID を照合し、既存の管理用 HTTPS API を呼び出す。利用者へのアプリロール割り当ては Graph クライアントの権限を変更しない。
`rename-saml-application` は登録時のテナント ID、アプリのオブジェクト ID、appId、サービスプリンシパル ID を照合する。
非ギャラリーアプリの設定は、運営者または `Application.ReadWrite.All` を持つクライアントだけが `PATCH` で変更できる。アプリでは表示名、`identifierUris`、`groupMembershipClaims`、`api.requestedAccessTokenVersion`、`web.redirectUris`、`web.homePageUrl` を受け付ける。サービスプリンシパルでは SAML の方式、割り当ての要否、署名証明書の拇印、`replyUrls`、`loginUrl` を受け付ける。`replyUrls` はアプリの `web.redirectUris` と同じ集合でなければ拒否する。それ以外の項目を含む要求は 400 とし、何も変更しない。
`entragraph.Open` で組み込んだ場合、選択した署名証明書を除く設定を SQLite の `entra_saml` に保存する。以前のリリースが作ったデータベースには、開くときに列を追加する。
CLI は更新前後に同名の別アプリを検出した場合に失敗する。表示名は認可判定や署名鍵の選択には使わない。
サービスプリンシパルとその Graph 権限の照会は、登録時と同じディレクトリ内のオブジェクト ID と割り当て ID を参照する。アプリの削除時には両方を破棄する。
管理者が `Application.ReadWrite.All` を明示的に割り当てたクライアントは、非ギャラリーのテンプレートからアプリとサービスプリンシパルを一括作成できる。テンプレートから作ったアプリは、管理者が資格情報や Graph 権限を与えていない場合に限り、削除もできる。`Application.Read.All` は照会専用とする。資格情報の発行と Graph 権限の付与は管理者に限定する。

ユーザー割り当てを操作するクライアントには、登録時に対象の `--tenant-id` と
`--assignment-permission AppRoleAssignment.ReadWrite.All` を明示する。
登録コマンドは新しいトークンで対象と権限の組を読み戻してから結果を保存する。
検証済みドメインを読むクライアントには、同じ方法で `--organization-permission Organization.Read.All` を明示する。ドメインは合成ユーザーのメールアドレスのドメインと一致する。
グループを検索または削除するクライアントには、同じ方法で `--group-permission Group.ReadWrite.All` を明示する。ディレクトリにグループは存在せず、作成もできない。検索は空の一覧を返し、ID を指定した取得と削除は 404 を返す。
合成 SAML のクレームマッピングは Graph が定義と関連を保持する。
IdP はサインイン時に割り当てを確認し、許可したマッピングだけを合成ユーザーに適用して署名する。
ポリシー権限はアプリの変更権限、ユーザー割り当て権限と独立している。
合成ユーザーのアドレスは `user-<オブジェクト ID>@tenant-<テナント ID の末尾 12 文字>.entra.invalid` とする。ドメインは 33 文字で、Amazon Cognito の IdP 識別子の上限 (40 文字) に収まる。以前のリリースはテナント ID の全体を使っていたため、既存のディレクトリでもアドレスが変わる。保存しているアプリは読み直す必要がある。アプリが AWS に渡す値は、起動のたびに[公式の API 定義と照合する](../aws-catalog.md#values-that-applications-pass-on-to-aws)。AWS が拒む値があれば起動しない。

組み込み用の `entragraph.Open` は SQLite に合成ユーザー、非ギャラリーアプリ、サービスプリンシパル、SAML 設定、割り当てを保持する。再オープンで所有世代を更新し、以前のトークン、資格情報、署名鍵は引き継がない。アプリの設定には `Application.ReadWrite.All` が必要で、利用者の割り当てには別途 `AppRoleAssignment.ReadWrite.All` と読み取り権限を要求する。管理者が `BindSAML` で選択したサービスプリンシパルについて、IdP は使い捨てコード検証後、署名直前に同じディレクトリで利用者の割り当てを再確認する。SP の署名証明書と ACS は従来どおり別途、明示的に登録する。

ディレクトリと結び付けた IdP は、同じサービスプリンシパルで発行・選択した証明書をメタデータと RSA-SHA256 署名に使う。拇印は照合用の識別子である。秘密鍵はプロセス内に限定し、Graph は公開証明書と属性だけを返す。証明書の未選択、期限切れ、切り替え後の旧鍵、所有世代の変更時には署名を拒否する。SQLite の再オープン後は再発行、選択、信頼先の再登録を行う。

既存のサービスプロバイダーに対しては [`entra-saml`](../azure-entra-local-saml.md#run-with-an-existing-service-provider) が合成 Entra IdP だけを起動する。呼び出し元はエンティティ ID、数値ループバックの HTTPS 応答先、公開署名証明書を明示する。サービスプロバイダー側でメタデータを登録し、鍵と利用者の割り当てを管理する。既存の署名検証、一回限りのコード、実行ごとの CA と終了時の削除を共用する。

別サブコマンド [`local-saml-setup`](../local-saml-setup.md) は、署名付き管理 API、Cognito の認証フロー、Entra SAML のテスト用 IdP を、それぞれ別の `127.0.0.1` HTTPS オリジンで起動する。Cognito の管理 API と認証フローは使い捨ての SQLite を共有する。起動時に新規プールと IdP 未割当のアプリクライアントを作る。管理リスナーは準備完了後も稼働し、運用者は署名付き API で IdP を登録して同じクライアント ID に紐づける。IdP の再保存は現行の同一設定を確認するだけで、保存内容や信頼は変更しない。管理トークンと合成ユーザーの一度限りのログインコードは別の資格情報で、どちらも起動出力には含めない。アプリは起動せず、指定されたコールバックにも接続しない。既定では 10 分で終了し、通常終了時はこの実行の状態を削除する。通常起動と `local-sso` は変更しない。任意の `--logout-url` を指定すると、同じアプリの HTTPS オリジンへの戻り先を払い出し時に固定し、合成 Entra IdP との署名付き Cognito シングルログアウトを検証できる。実 Entra との相互運用や発行済み JWT の失効は対象外。

対話モードで認可要求に `identity_provider` がない場合は Cognito の `/login` を開く。アプリクライアントに割り当てられた有効な IdP のうち、コールバックと要求スコープを許可するものだけを表示する。表示時に Cookie や認証要求は発行しない。利用者の選択後、通常の認可処理がその時点の登録と署名用証明書を再検査する。

ローカル Cognito は、同一サイトからの公開鍵取得のたびに、有効なアプリクライアントとプロバイダーの組み合わせを確認する。登録済みの HTTPS コールバックとオリジンが一致した場合だけ、そのオリジンに JWKS の読み取りを許可する。メタデータ、管理 API、資格情報付きの共有には適用しない。

認可要求の `lang` は Cognito 側で検証し、署名付き SAML 要求には転送しない。ログアウト先は明示登録した同一オリジンの `/` も選べる。ログインのコールバックには引き続きルート以外のパスを指定する。

`--client-scopes` は、IdP 未割当のクライアントを作成するときに許可するスコープを指定する。必須の `openid` と `email`、任意の `profile` と明示したリソーススコープを合わせて最大 16 件とする。管理 API からこの上限を広げることはできない。`profile` を指定すると署名対象に合成の表示名を含め、属性マッピングに `name` を追加する。`--client-scopes` または `--pre-token-generation` を指定すると、起動結果に合成ユーザーの `subject` と `email` を含める。

IdP の登録と割り当ては起動後に外部の運用者または設定スクリプトが署名付き管理 API で行う。プロバイダーを保存しただけではサインインできない。既存のクライアントに割り当てた後、プロバイダーとクライアントを読み戻して設定を確認する。

`--provider-name` で指定した Entra 登録ごとに信頼設定とクライアントの紐づけを分離する。合成 Entra の署名済み NameID とオブジェクト ID の一致を確認し、ID トークンの `identities` に登録名と識別子を含める。
`--pre-token-generation` を指定した場合のみ、認可コードと PKCE の照合後に継承した専用ソケットで V1 トリガーを呼び出す。トリガーによる追加は ID トークンの `custom:*` 属性に限定し、失敗時はトークンを発行しない。
`--parameter-store` を指定した場合は、同じ実行の署名付き管理 API に SSM の `GetParameter` と `PutParameter` だけを追加する。

`--interactive` は `--logout-url` との併用時だけ受け付ける。手動試験用プロセス、TLS 証明書、IdP メタデータは最長 8 時間の試験に対応する。合成 Entra のサインイン画面から、同じ IdP の `/{tenant}/saml2/settings` で接続先、属性名、署名証明書の指紋を確認できる。読み取り専用で、ユーザー情報やコードは表示しない。

通常は署名済みのログアウトまたは失効後に次のログインを開始する。`--interactive --parallel-sign-ins` では同一の合成アカウントで最大 8 セッションを扱い、それぞれ発行済みの SessionIndex と署名を照合してログアウトする。認証のたびに新しい署名付き要求を検証し、使い捨てコードを専用ファイルに発行する。入力中のフォームは最新の 1 件だけが有効となる。認証要求、アサーション、認可コード、JWT の有効期間と検証条件は従来どおりとする。

[ローカル Entra OIDC 検証フィクスチャ](../azure-entra-verification-fixture.md)は、明示的な別コマンドで数値ループバックにだけ待ち受ける。通常のゲートウェイや Azure の権限は変更せず、検証用メタデータと一時公開鍵を返す。テスト用トークンは明示指定した起動出力に限り、実テナント、ログイン、SAML、HTTP発行には対応しない。

Azure Queue は Blob と独立したプロバイダールートを持ち、固定 account・owner・environment に結びつくローカル SQLite にメッセージを保存する。受信と更新は表示予約と pop receipt を更新し、削除は現在の receipt を要求する。Console と API リファレンスは同じ所有者境界とデータプレーンを使う。アカウント全体のキュー一覧や Azure RBAC は模倣しない。[操作範囲と検証条件](../acceptance/azure-queue.md)。

Azure のデータプレーンは、要求の検査、所有者の確認、JSON の読み取り、API リファレンスを共通の部品 `internal/azure/internal/dataplane` で行う。所有者を最初に確かめ、対象があるかどうかは所有者にだけ答える。鍵の署名、SAS、Entra のトークン、RBAC は検査しない。

Azure App Configuration は、ARM のカタログにある構成ストアの中身を、専用のテーブルに保存する。どの行もストアの行を外部キーで参照し、ストアを消すと一緒に消える。キーと値の変更は、前の状態を履歴として残す1つの行の追加で、一覧、過去の時点、スナップショットは同じ行から読む。履歴とスナップショットには、ストアごとの上限と全体の上限がある。`publicNetworkAccess` が `Disabled` のストアは 403 で断る。[操作と制限](../azure-app-configuration.md)。

Azure Table Storage は、Blob・Queue と同じ固定のストレージアカウントに、型付きのエンティティを保存する。変更のまとめ書きは1つのトランザクションで保存し、1つでも断ったら全部を取り消す。一覧の応答は返す JSON の大きさで切り、JSON は SQLite の接続を返してから作る。[操作と制限](../azure-table-storage.md)。

Azure Key Vault は、ARM のカタログにある vault の秘密と鍵を、版ごとの行に保存する。秘密の値と秘密鍵は、Secrets Manager・KMS と同じように、チームの SQLite のファイルに暗号化せずに置く。シミュレーターはこのファイルを `0600` で作る。値は一覧、エラー文、ログに出さない。鍵の生成と計算は、SQLite の接続を返してから行う。削除した秘密と鍵は保持期間のあいだ残るが、vault を消すと、消去保護があっても中身はすぐに消える。`publicNetworkAccess` が `Disabled` か、既定のネットワーク規則が `Deny` の vault は 403 で断る。アクセスポリシーと RBAC は評価しない。[操作と制限](../azure-key-vault.md)。

CLI token authorityはoperatorと15分participantを区別し、participant identity header上書きを拒否する。主催ホストはチームごとに別プロセス/DB/tokenを管理し、ログイン済み利用者とチームを認可する。単一プロセス内のidentity選択でチーム分離しない。library compositionのserver.Newは認証を自動追加しない。

SQLiteは既存のncruces SQLite/Wasm engineをGo process内で実行する。外部SQLite実行ファイルやWasm runtimeサービスは不要。有限quotaと接続数制限を維持し、実AWSの整合性/リージョン/アカウント/クォータ全体を再現しない。

[Route 53のPTRレコード](../route53.md)は、公開ゾーンのSQLiteに保存した名前をTestDNSAnswerで返す。外部DNSへの問い合わせや実IPアドレスの逆引き設定は行わない。認証済みの通常コンソールでは既存公開ゾーンとレコードを参照し、1件のPTRを選択ゾーンの同じネイティブ認可で作成できる。INSYNC受領証と同じ名前・種類・TTL・値の再読で確認する。ゾーンの変更、上書き、削除、限定ハンドオフは[この画面の対象外](../route53.md#console-browse-public-zones-and-create-one-ptr)。

VPC コンソールは「VPC のみ」を既定にし、既存のネイティブ CreateVpc を使う。「VPC など」は、認証済みのシミュレーター管理者だけが CloudFormation に新規 VPC とサブネット 1 つの固定テンプレートを送る。参加者ブラウザーにはスタック出力が開示されないため、この選択肢を表示しない。新規スタックが両方を所有し、作成受領証の正確なスタック ID で再取得できたときだけ成功を表示する。ネイティブ EC2 所有 VPC への追加や、実ネットワークの作成は行わない。[対応範囲](../ec2-read-discovery.md#console-vpc-and-one-subnet)。

VPC コンソールの「VPC を削除」は、AWS コンソールと同様に、EC2 管理の VPC とともに削除する構成要素（保存済み IPv4 ルート、明示的なサブネットの関連付け、メイン以外のルートテーブル、接続中の EC2 管理インターネットゲートウェイ、セキュリティグループ、ネットワーク ACL、サブネット）と、先に利用者が削除すべきもの（VPC のサブネットやセキュリティグループを使うロードバランサー、CloudFormation 管理のゲートウェイ）を確認前に分けて示す。一覧を読めない種別があれば何も削除しない。確定時に読み直して確認時と一致したときだけ、既存の個別 API と読み戻しで順に削除し、最後に `DeleteVpc` を呼ぶ。各段階で未確認の構成要素を見つけたら止め、最初の失敗でも止めて削除済みと残件を示し、完了とは表示しない。ゲートウェイの手順で止まり、そのゲートウェイがすでに VPC から切断されているときは、読み直した一覧に出なくなるため、中断の通知でそのゲートウェイを示す。切断の応答を確認できなかった場合も、読み直した一覧から判定する。単一トランザクションではない。`DeleteVpc` の API は変えず、依存が残れば従来どおり `DependencyViolation` で拒否する。[コンソールの削除](../ec2-vpc-console.md#delete-a-vpc-with-its-components)。

VPC の左ナビゲーションの [サブネット](../ec2-native-subnet.md) は、
既存の DescribeVpcs と DescribeSubnets の範囲を照合し、同一リージョンの保存済み行だけを表示する。
単独の作成ページは EC2 管理 VPC のみ選択可能で、保存済みサブネットを確認して詳細に進む。
ルートは実 API の明示的な関連付けまたは確認済みのネイティブメインテーブルのみ表示する。
サブネット名・タグ・ACL の関連付けは新設しない。

[VPC の DNS 設定](../ec2-vpc-dns-attributes.md)は、EC2 Query で DNS 解決と DNS ホスト名の設定値を1項目ずつ取得・更新する。対象の VPC ARN と操作ごとに認可する。CloudFormation 管理の VPC は両方の所有権記録を照合した上で参照のみ可能。EC2 管理の VPC は同じ行に永続化し、同じ値を再送しても行のリビジョンを増やさない。コンソールは同じ API を使い、項目を順に保存・再取得し、後の項目だけ失敗した場合は途中結果を表示する。DNS の名前解決やホスト名の配布は行わない。

[EC2 管理 VPC の名前とタグ](../ec2-read-discovery.md#native-vpc-tag-editing)は、`CreateTags` / `DeleteTags` で一つの VPC に一つずつ設定する。操作と VPC ARN で認可し、SQLite トランザクション内でネイティブ所有権・CloudFormation の宣言・既存行の正規化済みデータを照合する。元の行と完全一致したときだけタグを更新し、保存結果を読み直す。DNS や経路のリビジョンは進めない。設定は既存の `DescribeVpcs` に現れる。CloudFormation 管理 VPC、VPC 以外のリソース、全タグ一括削除は対象外。停止中コピーのファイル指紋に紐づく旧メインルート修復の計画は、タグ変更後のファイルには再利用できない。

選択した VPC の[リソースマップ](../ec2-vpc-console.md#read-only-resource-map)は、通常のサインイン済みコンソールで、選択リージョン・利用中の演習 ID に紐づく既存の Describe API を使う。サブネット、ルートテーブル、インターネットゲートウェイの一覧は独立に取得し、まとめて同時点の状態を保証しない。サブネットの明示的な関連付けが優先される。暗黙の関連付けは、整合したサブネットとルートテーブルの一覧に、選択した EC2 管理 VPC のメイン関連付けと CIDR が一致する `local` ルートがある場合だけ表示する。ゲートウェイへのルートは、同じ VPC への接続と所有元を確認できた保存済みの宛先だけを表示する。

権限不足や整合性の確認に失敗した一覧を空として扱わない。取得できた関係は確認できない関係と区別し、選択・リージョンの変更やタブを閉じた後は古い応答を表示しない。DNS などの変更結果を再取得している間はタブの切り替えを止める。[形式モデル](../../formal/EC2VpcResourceMap.tla)が扱うのは、読み取り結果を正規化した後の有限の関係と表示の分類まで。API の実装やブラウザーの実行順序の証明ではない。通信の転送、到達性の判定、EC2 インスタンスの起動は行わない。

API Reference の EC2 用プリセットは、既存の Query API の `DescribeInstances` を呼び、選択リージョンに記録されたメタデータを表示する。起動や稼働確認は行わない。

ネイティブ EC2 の [DescribeSecurityGroups](../ec2-read-discovery.md#security-group-readback) は、既存の EC2 IAM 判定とリージョンの範囲内で CloudFormation 管理グループと未接続のネイティブグループを読む。グループと親 VPC の型付き所有権を同じ SQLite スナップショットで照合し、テンプレートの初期値ではなく今の TCP/IPv4 受信ルールを返す。XML 1.0 で値をそのまま返せない行や壊れた所有権があれば一覧全体を拒否し、保存内容は変更しない。通常のサインイン済み VPC コンソールも同じ API と IAM を使い、選択した CloudFormation 管理の VPC に属するグループだけを表示する。権限不足、読み取り失敗、空の結果は区別する。セキュリティグループの変更やパケット処理は対象外。

[DescribeRouteTables](../ec2-read-discovery.md#route-table-readback) は、CloudFormation 管理とネイティブ EC2 管理のテーブルを同じリージョンの SQLite から返す。新規の EC2 管理 VPC にはメインルートテーブルを同じトランザクションで作成し、その VPC 内の各テーブルに書き換えできない IPv4 `local` を記録する。メインの関連付けにサブネット ID は付かず、通常の Console は現在のサブネットと全テーブルを読んで暗黙にメインを利用するサブネットを区別する。既存 VPC は自動移行せず、CloudFormation の設定と所有権も変えない。

EC2 管理のメイン以外のルートテーブルは、[`CreateTags` / `DeleteTags`](../ec2-read-discovery.md#native-route-table-tag-editing) で 1 件ずつタグを変更できる。`ec2:CreateTags` / `ec2:DeleteTags` を対象テーブルの ARN で評価し、制約は VPC のタグと同じにする。メインルートテーブルはタグを持たない不変条件を保つため、CloudFormation 管理のテーブルとともに `UnsupportedOperation` で拒否する。タグはテーブルの保存行にあり、ルート・明示的な関連付け・所有権は変えず、再起動後も保たれる。Console のルートテーブル詳細の「タグ」は、操作前後にテーブルを ID で読み直し、読み戻せた場合だけ変更を表示する。

EC2 管理のセキュリティグループも、[`CreateTags` / `DeleteTags`](../ec2-read-discovery.md#native-security-group-tag-editing) で 1 件ずつタグを変更できる。`ec2:CreateTags` / `ec2:DeleteTags` を対象グループの ARN で評価し、制約は VPC のタグと同じにする。CloudFormation 管理のグループは `UnsupportedOperation` で拒否する。タグは説明と同じグループの保存行にあり、グループ名と保存済みルールは別の行にある。タグの変更はタグだけを書き換え、説明・グループ名・ルールは変わらず、再起動後も保たれる。Console の「セキュリティグループ」ページは、操作前後に VPC のグループ一覧を読み直し、名前・説明・ルールが変わっていないことを確かめてから変更を表示する。

[旧ネイティブ VPC のオフライン修復](../ec2-legacy-native-main-repair.md)は、停止した SQLite の別コピーに対するローカルファイル所有者専用の CLI。読み取り専用の `plan` と、元のバイト列・対象リージョン・VPC ID に紐づく `apply` を分ける。排他トランザクションで親と既存テーブルの世代を更新し、1行のメインテーブルを追加する。既存の関連付け、静的ルート、リプレイ記録、IAM、CloudFormation や他の VPC は変更しない。起動、API、Console に修復の書き込み経路は追加しない。

明示的なサブネット関連付けの検索（`association.subnet-id`）は、リージョン全体の整合性検査と IAM 判定の後に行い、暗黙の利用は結果に含めない。ネイティブのテーブルとサブネットは、同じ VPC 内で [明示的に関連付け・変更・解除](../ec2-read-discovery.md#native-subnet-route-table-associations)できる。変更時は変更先テーブルの IAM 許可も確認し、同じトランザクションで以前の関連付け ID を廃止する。`MaxResults=5..100` は同じリージョン、利用者、条件、読み取った状態に結び付け、表示と操作完了は全ページの確認後に行う。単一表の `RouteTableId.1` とページ指定は併用しない。メインは親 VPC の削除時にのみ削除し、他の依存関係が残る場合は拒否する。実通信は扱わない。

[インターネットゲートウェイ](../ec2-internet-gateways.md)は、未接続で作成し、EC2 管理の VPC と 1 対 1 で接続・切断できる。両端点の IAM 許可、同一リージョンと所有権、依存関係、保存後の状態を確認し、接続中はゲートウェイも VPC も削除できない。CloudFormation 側は同じ SQLite スナップショットで型付き所有権と保存済みネットワークを照合し、表示だけ行う。EC2 管理のゲートウェイは、接続中でも `CreateTags` / `DeleteTags` で 1 件ずつタグを変更できる。タグはゲートウェイの保存行にあり、接続行・ルート・リビジョンは変えない。Console は最大100件ずつの一覧を取り直し、接続・切断では対象 ID の個別確認も行う。一覧で選んだゲートウェイの「アクション」から接続・切断・タグ管理・削除へ進み、使えない操作には理由（削除前の切断など）を示す。途中結果や古い応答から成功を表示しない。経路やパブリック IP の設定、ゲスト起動、実通信は扱わない。

[ネイティブ IPv4 ルート](../ec2-native-default-route.md)は、同じネイティブ VPC に属するルートテーブルと接続済みゲートウェイに向けて、テーブルごとに最大 16 個の正規化した CIDR を保存できる。`ReplaceRoute` は保存済みの宛先を指定し、同じトランザクション内で経路を削除して新しいターゲットで作り直す。失敗時には元の経路を保持する。デフォルト以外は VPC 内や予約範囲と重複できない。書き込みと同一 SQLite トランザクションで所有権・依存関係・保存結果を照合し、ルートが残る間は表の削除やゲートウェイの切断を拒否する。コンソールでターゲットを変更する際は、送信直前に保存済みの全ルートと表示内容を照合する。書き込み後に対象の表を個別に再照会し、表示中のリージョンと利用者の応答で、他の宛先を含めた全ルートの一致を確認してから成功を表示する。経路設定の保存のみで、通信の転送や到達性は扱わない。

[既存 VPC のネイティブ IPv4 サブネット](../ec2-native-subnet.md)は、EC2 管理の親 VPC に対して追加・参照・削除できる。Console と SDK は同じ EC2 API と SQLite を使い、CloudFormation の所有権を変更しない。ルーティングやゲストの到達性は扱わない。
[保存済みの EC2 管理サブネットの名前とタグ](../ec2-native-subnet.md#native-subnet-tag-editing)も、一つの ID と一つのタグを指定する。VPC タグと同じ Query 処理を使い、対象をサブネット ARN で認可する。サブネットと親 VPC の所有権・CloudFormation の宣言・正規化済みドキュメントを同じ SQLite トランザクション内で検証する。更新対象は既存のサブネット行のタグだけで、サブネットのリビジョン、パブリック IPv4 設定、親 VPC の DNS と経路を変更しない。エラー時は途中の変更を確定せず、既存の `DescribeSubnets` から保存済みのタグを取得する。作成時のタグ、スタック管理のサブネット、パケットの挙動は対象外。

[ネイティブのセキュリティグループとネットワーク ACL](../ec2-read-discovery.md)は、同じ VPC に保存できる未接続の設定である。Console と SDK は同じ Query API で保存・再照会し、セキュリティグループのインスタンスへの関連付けや、通信の制御は扱わない。子が残る VPC の削除を拒否する。

[未接続ネットワーク ACL の IPv4 ルール](../ec2-detached-network-acls.md)は、作成・置換・削除ごとに対象 ACL の ARN で認可し、同じリージョン内で ACL と親 VPC の所有権・CloudFormation の宣言・保存後の状態を照合する。ルールは ACL の既存 SQLite 行に保存し、ACL の削除とともに消える。方向ごとに 1〜32766 の番号で最大 20 件。最終の拒否ルールは変更できない。確認には同じ ACL の `DescribeNetworkAcls` を使う。パケットの許可・拒否は扱わない。

[ネイティブサブネットの ACL 関連付け](../ec2-detached-network-acls.md#change-a-subnets-saved-network-acl)は、新規の EC2 管理 VPC のデフォルト ACL と、そのサブネットの現在の関連付けを、VPC とサブネットのライフサイクルと同じ SQLite トランザクションで保存する。対象サブネットと同じ VPC の選択先 ACL の両方を認可し、一つの関連付けだけを更新する。SDK とコンソールは同じ保存済みの関連付けを再取得する。既存の未対応 VPC や CloudFormation は自動移行せず、経路や通信は変更しない。


[VPC コンソールの個別ページ](../ec2-vpc-console.md)は、リージョン付きの VPC・サブネット・ルートテーブル・インターネットゲートウェイ・ネットワーク ACL・セキュリティグループの閲覧経路を提供する。ページの表示と操作は対応する API の通知、認証とセッション範囲、同じリージョンの再照会に基づく。リンクは API の認可を増やさない。応答を待つ間は画面内の移動を止め、ブラウザー履歴で離脱した場合は現在の画面用の照会を破棄する。既存の VPC からも個別設定を閲覧できる。実通信・インスタンスの配置要件は変えない。

CloudFormation の「スタックを作成」はテンプレート、詳細、オプション、確認の 4 ステップで進む。YAML / JSON の入力またはファイル選択後、同じリージョンと演習 ID で ValidateTemplate を呼ぶ。本文を変更すると、検証結果、パラメーター、IAM の承認を破棄する。空欄は省略し、明示的に承認した場合のみ要求された capability を CreateStack に送る。返却されたスタック ID を確認して履歴を開く。VPC とサブネットの例は標準起動で利用できる。更新と変更セットは未対応。API の `GetTemplate` は、作成時に受け取った本文をそのまま返す。参加者には返さない。`DeleteStack` は `ClientRequestToken` を受け付け、同じトークンの再送で後から作った同名のスタックを消さない。詳細は [CloudFormation の説明](../cloudformation-rest.md#read-the-template-back-and-repeat-a-deletion)。

スタックの ID は、AWS と同じく UUID で終わる。テンプレートは、この ID を `Fn::Split` と `Fn::Select` で分けて、短い名前を作ることがある。前の版が作ったスタックは、32 文字の 16 進数の ID のまま読めて、消せる。コンソールは、自分が作った直後のスタックの ID だけ、UUID の形かを確かめる。[組み込み関数](../cloudformation-intrinsics.md)の `Fn::Join` と `Fn::Split` は、区切りにテンプレートの文字列だけを受け取り、`Conditions` の中では断る。使えない書き方は、リソースを作る前とカスタムリソースの関数を呼ぶ前に断る。`Name` の無い `AWS::SSM::Parameter` の名前は、スタックの ID と論理 ID から決めるので、同じスタックの中では変わらない。

EC2 の「インスタンスを起動」は名前、AMI、固定のインスタンスタイプとネットワーク設定、概要を同じページに表示する。EC2 から同一リージョンの VPC 作成画面に移動できる。インスタンス作成が可能な管理者のみに、起動設定の先頭の AMI ID を instanceStackImageId として返し、フォームの初期値にする。実行時に VM プロバイダーが設定済み ID と照合する。

[EC2 コンソールのテンプレートプレビュー](../ec2-read-discovery.md#instance-launch-preview-is-not-a-launch)は、現在の演習 ID とリージョンで既存の `ValidateTemplate` のみに接続する。パラメータ名と IAM の確認項目を返すが、既定値の内容やリソースは表示・保存しない。AMI の有無、起動権限、ゲストの実行可否は検証せず、インスタンスは起動しない。

EC2 インスタンス一覧の作成は、テンプレートプレビューと別の操作。認証済みループバックの管理者が管理者 ID を選択し、明示的な Battle VM 実行環境が作成を受け付ける場合だけ利用できる。同一スタックに受信ルールのないネットワークと IAM ロール／プロファイルを含む固定構成を生成し、設定済み AMI エイリアスで既存の `CreateStack` に送る。権限評価や実行経路は変えない。応答した Stack ID の `CREATE_COMPLETE` と対応するリージョンの EC2 保存行を照合し、未確認時に作成を再送しない。保存済みの状態はゲストの現在の稼働確認ではない。

Session Manager の[ターミナル](../ssm-terminal.md)は、仮想マシンの中のリレーが持つ 1 本の通信路を使うので、セッションは仮想マシンごとに 1 つに限る。通信の形は 2 つある。コンソールは、シミュレーターだけの JSON を使う。署名した `StartSession` には AWS と同じパスの `StreamUrl` を返し、AWS の `session-manager-plugin` が公開されたソースの形のまま使える。セッションの記録、権限の確認、上限は、どちらも同じものを使う。`StartSession` は、画面が閉じたか接続が切れた前のセッションを終わらせてから始める。同じ STS セッションからならすぐに、別の STS セッションからなら切断の 10 秒後に置き換える。前の画面が開いている間は `TargetNotConnected` で断る。セッションと、参加者の[コンソールへのサインイン](../console-sessions.md)は、サインインのコードを発行した STS セッションの期限まで続き、それより長くは続かない。同じブラウザーで新しいコードを使ってコンソールへサインインすると、前のサインインで開いたターミナルは残り、新しいサインインの終わり（サインアウトまたは期限）で一緒に閉じる。

[AWS CloudShell](../cloudshell.md) は、スタックの仮想マシンと同じ起動処理で、スタックにも VPC にも属さない仮想マシンを 1 台だけ動かす。1 つのシミュレーターは 1 チームのものなので、同時に使えるのは 1 つのロールセッションに限り、同じロールセッションの人は 1 つのシェルを共有する。開く、使う、止める操作のたびに、参加者のロールの `cloudshell` の権限を確かめる。AWS CLI は、メタデータのアドレスから、サインインした本人のロールセッションの資格情報を受け取る。この資格情報は、コンソールのサインインが終わるか、仮想マシンが止まると、すぐに使えなくなる。20 分入力がないか、12 時間たつと止まり、ディスクと記録を消す。AWS は CloudShell の API を公開していないので、`/_simulator/v1/cloudshell` はこのシミュレーターだけの契約である。コンソールは、参加者のサインインにだけ、上のバーに CloudShell のボタンを出す。使える環境では、機能一覧の `consoleHandoff.services` に `cloudshell` が入る。

仮想マシンの公開ポートには、`/_ec2/{region}/{instance-id}/{port}/{path}` で接続する。同じスタックの [Application Load Balancer](../elb.md#instance-targets) からも同じ通信路で届くが、セキュリティグループは接続元をロードバランサーのネットワークインターフェイスとして判定する。[Lambda の関数 URL](../lambda.md#関数url)と同じく、応答するのはシミュレーター自身のポートだけで、通常のローカル認証も要る。セキュリティグループを確かめてから、既存のプローブと同じ通信路（メタデータの分を除いて同時 7 接続、4 分に 1,024 接続、1 分 64 MiB）で HTTP を 1 往復だけ通す。要求の取り消し、時間切れ、1 接続の上限（1 MiB、4,096 フレーム）の超過は、その接続だけを閉じ、仮想マシンの通信は切らない。受信の待ち行列があふれたフレームは、実際のネットワークと同じく捨て、TCP の再送に任せる。メモリーはインスタンスタイプどおりに割り当て、`MetadataOptions` は応答の TTL として実際に効かせる。

Telecom Network Automation は `--enable-telco-automation` を指定した起動時だけ、設定済みプロジェクトの所有者に v1 のブループリント操作を公開する。チームの SQLite にプロジェクト番号と所有者を固定し、リージョンと名前で下書きと承認済みの版を区別する。承認時の版の追加と状態変更は同じトランザクションで行う。削除時は外部キーで全履歴を削除する。演習用の `lab` でファイルを編集し、GKE の作成やファイルの実行は行わない。[範囲と制約](../gcp-telco-automation.md)。

Google Cloud License Manager は有効化した project の所有者を確認し、リージョン内の製品と構成を SQLite で一意に結び付ける。構成の変更と operation の結果を同じトランザクションに保存し、再起動時に完了結果を公開する。[対応 API と範囲](../gcp-license-manager.md)

Cloud Storage for Firebase は、運営者が `--enable-firebase-storage` で登録した project の所有者に、既存の Cloud Storage バケットのリンク・参照・一覧・解除を提供する。リンクはバケット行への外部キーを持つ行で、バケットの削除とともに消え、同名で再作成したバケットには引き継がれない。解除してもバケットとオブジェクトは変わらない。デフォルトバケット、Security Rules、クライアント SDK のオブジェクト API は 501 で拒否する。[対応 API と範囲](../gcp-firebase-storage.md)

Google Cloud Error Reporting は構成済みプロジェクトの owner を確認し、元の Cloud Logging エントリと派生イベントを同じ SQLite transaction で保存する。グループの状態変更とプロジェクト全体のイベント削除は元ログを保持し、SDK、Scalar とコンソールは同じデータを読む。[契約と制限](../gcp-error-reporting.md)

Google Cloud Profiler v2 は構成済みプロジェクトの owner を確認し、gzip 圧縮の pprof データを上限付きで展開して検査してから、元のバイト列のまま SQLite に保存する。オンラインの取得は、デプロイと種類ごとに 1 分に 1 回だけ割り当て、それ以外は待ち時間を付けて ABORTED を返す。プロファイルの収集そのものは行わない。[契約と制限](../gcp-profiler.md)

Google Cloud Batch は構成済みプロジェクトの owner を確認し、ジョブと全タスクを受理時のトランザクションで SQLite に保存する。ワーカーは Lambda と同じ隔離インタープリターの 2 枠のうち最大 1 枠で、Python スクリプトを 1 タスクずつ実行する。実行中はトランザクションを開かない。状態、時刻、終了コードは実際の実行だけから記録し、停止で中断した実行は失敗として記録して再試行の規則に従う。コンテナー、シェル、VM、ログ保存は名前を示して拒否する。[対応 API と制限](../gcp-batch.md)

Google Cloud SQL は構成済みプロジェクトの owner を確認し、MySQL と PostgreSQL のインスタンス設定、要求されたデータベース、ユーザー、バックアップを SQLite に保存する。データベースサーバーを持たないため、インスタンスは PENDING_CREATE のまま、サーバーが必要なオペレーションは PENDING のままとし、RUNNABLE を返さない。状態の列は持たない。設定の変更と削除は実際に行い、削除した対象を待つオペレーションはエラーで終了する。パスワードはデコード時に検査して破棄し、保存も返却もしない。[対応 API と制限](../gcp-cloudsql.md)

[Cloud Location Finder v1](../gcp-catalog.md#cloud-location-finder) は、設定済みのプロジェクトの所有者に、Compute Engine と共通の 5 リージョンと 16 ゾーンを返す。管理画面と公式 SDK は同じ読み取り専用の一覧・詳細 API を使う。国、種別、プロバイダー、親リージョンで絞り込める。実測値を必要とする遅延検索は 501 を返す。

[Google Cloud API Gateway v1](../gcp-catalog.md#api-gateway) は、グローバルな API とその子である API 構成をカタログに保存する。リージョンごとのゲートウェイは同じプロジェクトの構成を参照する。参照先の確認と変更は書き込みと同じトランザクションで行い、利用中の構成や子が残る API の削除を拒否する。構成に保存した Swagger 2.0 の JSON は、取得時に `view=FULL` を指定した場合だけ返す。一覧と操作履歴には含めない。操作の完了は設定の保存を示す。ホスト名の割り当て、公開、通信の転送は行わない。

Google Cloud Managed Lustre は汎用の Google Cloud カタログで提供し、公開されている Discovery 文書から取り出したモデルを使う。ファイルシステムを持たないため、インスタンスは理由を付けて CREATING のままとし、マウントポイントを返さない。作成のオペレーションは完了させず、待っている対象を別の表に記録する。対象を削除すると、同じトランザクションでエラーとして終了する。完了していないオペレーションは、履歴の上限を超えても消さない。ファイルシステムが必要な操作は理由を付けて拒否する。[対応 API と制限](../gcp-catalog.md#managed-lustre)

Google Cloud の Cloud Network Insights は、汎用の Google Cloud カタログの Network Management API v1 で提供する。1 プロジェクトに 1 つの network monitoring provider を、場所 `global` だけに保存する。計測に使う AppNeta のインスタンスを持たないため、provider は理由を付けて ACTIVATING のままとし、monitoring point と経路の一覧は空を返す。計測値は作らない。アクセストークンと、監視点の設定・導入用ファイルを渡す操作は、理由を付けて 501 で拒否する。[対応 API と制限](../gcp-catalog.md#cloud-network-insights)

Google BigQuery v2 は構成済みプロジェクトの owner を確認し、データセット、テーブル、行、クエリジョブとその結果を SQLite に保存する。クエリは GoogleSQL の SELECT の一部を自前の構文解析器と評価器で実行し、利用者の文字列を SQLite の SQL として渡さない。必要な行を短いトランザクションで読み、閉じてから、行数、結合の組、グループ、評価の手数、時間の上限の中で 1 件ずつ評価する。対象外の構文は位置を付けて invalidQuery で拒否する。totalBytesProcessed はシミュレーターが数えた論理サイズだけを返す。[対応 API と制限](../gcp-bigquery.md)

Google Cloud Bigtable は構成済みプロジェクトの owner を確認し、Admin API v2 と Data API v2 の REST マッピングを既存のリスナーと認証で提供する。gRPC サーバーは持たないため、gRPC のクライアントライブラリは接続できない。インスタンス、クラスタ、アプリ プロファイルは設定だけで、ノードは動作しない。行はバイト順のセルとして SQLite に保存し、テーブルを削除すると外部キーで消える。行の変更は、読み取りと書き込みを別の短いトランザクションに分け、その間はエンジンの排他制御で同じ行を守り、フィルターや変更の計算中はトランザクションを開かない。ガベージ コレクションのルールは読み取りと書き込みのたびに適用する。[対応 API と制限](../gcp-bigtable.md)

Google Cloud Universal Ledger v1 は構成済みプロジェクトの owner を確認し、1 つのローカル台帳を SQLite に保存する。台帳は、運営者が `--universal-ledger-operator-key-file` で渡す最初の platform operator の公開鍵から始まり、秘密鍵は受け取らない。署名付きの protobuf メッセージは、依存を足さずに標準ライブラリだけの小さな読み取り器で読み、知らないフィールドは拒否する。ECDSA P-256 の署名と順番の番号を確かめ、役割、残高、発行上限、清算、まとめて実行する chain を 1 つのトランザクションで処理する。途中で失敗した取引は、送り手の順番の番号だけを進める。chain の後ろの取引は、その時点の鍵で署名を確かめ直す。検証者、合意形成、コントラクトは持たず、対応しない鍵の形式と操作は理由を付けて 501 で拒否する。Google のネットワークには接続しない。[対応 API と制限](../gcp-universal-ledger.md)

Google Cloud Media CDN は構成済みプロジェクトの owner を確認し、サービス、オリジン、キーセットと参照関係を SQLite に保存する。参照中のリソースは削除できない。シミュレーター独自のローカルパスは、ほかのパスと同じトークンを要求し、ホスト、パス、ヘッダー、クエリでルートを選び、Ed25519 の公開鍵で署名付きリクエストを検証する。オリジンとして読むのはローカルの Cloud Storage バケットだけで、ほかのアドレスには接続せず 502 を返す。応答はキャッシュキーと TTL に従ってプロセスのメモリーに保存し、ヒットとミスを実際の動作だけから報告する。エッジロケーション、IP アドレス、証明書、DNS は持たず、評価しない設定は保存せずに拒否する。[対応 API と制限](../gcp-media-cdn.md)

Google Cloud Dataflow v1b3 は構成済みプロジェクトの owner を確認し、クラシック テンプレート Word_Count のジョブを受理時のトランザクションで SQLite に保存する。パイプラインは Go で実装し、テンプレートファイル、コンテナ、ワーカー VM は持たない。ワーカーは 1 件ずつ実行し、同じプロジェクトの Cloud Storage オブジェクトを 1 個ごとの短いトランザクションで読み、閉じてから単語を数える。出力オブジェクト、指標、状態 DONE は 1 つのトランザクションで保存するので、停止、キャンセル、上限超過では出力を残さない。ほかのテンプレート、Flex Template、jobs.create、ストリーミングは理由を付けて拒否する。[対応 API と制限](../gcp-dataflow.md)

Google Cloud Workflows v1 と Workflow Executions v1 は構成済みプロジェクトの owner を確認し、YAML か JSON の定義を配置時に組み立て、実行ごとに版を固定して Go で評価する。外への HTTP、コネクター、コールバックを使う定義は配置時に拒否する。続きに使うのは、保存した乱数の種と待ちが終わった時刻だけで、再起動の後は同じ計算をやり直して続きから進む。計算と待ちはトランザクションの外で行い、同時に計算するのは 2 件まで、動ける実行は 10 件までとする。式の深さ、文字列、変数の合計、手順の数を先に確かめ、計算は決まった予算と合計 60 秒で終わる。取り消しと停止は計算の途中でも効く。[対応 API と制限](../gcp-workflows.md)

Google Cloud Run functions は Cloud Functions API v2 で構成済みプロジェクトの owner だけに提供する。同じプロジェクトの Cloud Storage にある ZIP か tar.gz を SQLite に写し、Python 3.12 の関数を既存の隔離した CPython/WASI で 1 件ずつ実行する。ホストのファイル、環境変数、プロセス、ネットワークは渡さず、Lambda の分の枠を残す。コンテナのビルド、パッケージの導入、サービスアカウント、公開アクセスは持たない。順番待ちは 10 秒、待ちを含む応答は 25 秒までとし、HTTP サーバーの書き込み制限より先に 429 か 504 を返す。[対応 API と制限](../gcp-functions.md)

Google Cloud Eventarc v1 は構成済みプロジェクトの owner を確認し、ローカルの Cloud Storage の作成、削除、メタデータの変更を、同じプロジェクトのワークフローか関数へ CloudEvents で届ける。イベントは SQLite のトリガーがオブジェクトの変更と同じトランザクションで記録する。ワークフローの開始は記録の削除と同じトランザクションなので 1 回だけ起きる。関数は呼ぶ前に試行を数え、失敗は 10 秒から 600 秒の間隔で 24 時間までやり直すので、2 回届くことがある。Pub/Sub などのほかのイベント、ほかの宛先、サービスアカウントの指定は拒否する。[対応 API と制限](../gcp-eventarc.md)

Google Cloud Earth Engine v1 は構成済みプロジェクトの owner を確認し、フォルダ、画像アセット、インポートの記録を SQLite に保存する。画像のピクセルは、同じプロジェクトの Cloud Storage にある非圧縮 GeoTIFF をリクエスト内で読み取ったもので、公開データカタログや見本の画像は持たない。式は、決めた一覧のアルゴリズムだけを Go で評価し、一覧にないものは名前を示して拒否する。画像は短いトランザクションで読み取り、閉じてから計算する。計算は 1 件ずつ実行し、式の大きさ、ピクセルのメモリー、時間を先に制限する。再投影、ピラミッド、地図、エクスポートは持たないため、元のピクセルと異なる縮尺や座標参照系の要求は拒否する。公式の Python クライアントが起動時に読む discovery 文書は、提供するメソッドの定義から生成する。[対応 API と制限](../gcp-earth-engine.md)

Google Cloud の Data Studio API v1 には資産を作る操作がないため、運営者が `--data-studio-assets-file` で 1 人の利用者と合成のレポート・データソースを渡す。ファイルは DB を開く前に全体を検査し、1 つでも誤りがあれば起動しない。資産、ゴミ箱の状態、共有は SQLite に保存し、完全に消した資産は同じファイルで再起動しても戻らない。構成済みプロジェクトの owner だけがその利用者として呼び出せ、資産の役割で操作を判定する。届かない資産は、存在しない資産と同じ 404 とする。検索は、文書を読み終えて DB の接続を返してから突き合わせる。レポートの描画とデータの接続は行わない。[対応 API と制限](../gcp-data-studio.md)

Google Cloud KMS v1 は構成済みプロジェクトの owner を確認し、鍵束、鍵、版を SQLite に保存する。Google IAM は評価しない。対称の暗号化、署名、復号、MAC を Go の標準ライブラリで計算し、ハードウェアと外部の鍵は持たない。鍵の材料は AWS KMS と同じく平文で、版ごとに専用の表の 1 行に置く。破棄の予約の期限が過ぎた版は、次の要求か起動の最初に、要求とは別のトランザクションで材料の行を消し、SQLite の secure_delete でその場所をゼロで上書きする。要求が拒否されても破棄は戻らない。RSA の鍵はトランザクションの外で 1 つずつ作り、待つ要求は 5 件までにする。応答、エラー、ログに材料を出さない。[対応 API と制限](../gcp-kms.md)

Google Cloud Secret Manager v1 と Parameter Manager v1 は構成済みプロジェクトの owner を確認し、全体とリージョンの秘密、パラメーター、版を SQLite に保存する。Google IAM は評価しないので、パラメーターの描画も同じ owner の秘密を読む。値は AWS Secrets Manager と同じく平文で、版ごとに専用の表の 1 行に置き、access、render、パラメーターの版の取得だけが返す。破棄、削除、期限切れ、遅らせた破棄では、Cloud KMS と同じ方法で行を消して上書きする。Pub/Sub へ知らせる回転と、顧客管理の鍵による暗号化は、理由を付けて拒否する。[対応 API と制限](../gcp-secret-manager.md)

Google Cloud Certificate Authority Service v1 は構成済みプロジェクトの owner を確認し、プール、テンプレート、認証局、証明書、失効リストを SQLite に保存する。Google IAM は評価しない。証明書と失効リストは Go の標準ライブラリで本当に署名し、返す前に連鎖、期間、パスの長さ、名前の制限を検証する。外から受け取る証明書は、鍵の大きさを確かめてから、トランザクションの外で連鎖の中の署名を調べる。認証局の秘密鍵は AWS Private CA と同じく平文で専用の表に置き、猶予の 30 日が過ぎるか、すぐに消す指定があると、Cloud KMS と同じ方法で消す。URL には何も公開せず、OCSP の応答もしない。[対応 API と制限](../gcp-certificate-authority-service.md)
Google Cloud Pub/Sub v1 は構成済みプロジェクトの owner を確認し、トピック、pull のサブスクリプション、スナップショット、メッセージを SQLite に保存する。メッセージの本体は 1 つだけ持ち、サブスクリプションごとに配信の状態を持つ。背景の処理はなく、要求のたびに、過ぎた確認応答の期限と有効期限をその時刻まで進める。再配信、順序キー、フィルター、デッドレター、seek は保存した状態を実際に変える。待つ pull はトランザクションを開かず、同時に 32 件までとする。push、BigQuery と Cloud Storage への書き出し、スキーマ、gRPC は持たず、理由を付けて拒否する。[対応 API と制限](../gcp-pubsub.md)

Google Cloud Tasks v2 は構成済みプロジェクトの owner を確認し、キューとタスクを SQLite に保存する。1 つのワーカーが、期限の来たキューを順番に選び、キューの速さと再試行の設定に従って、同じプロジェクトの App Engine のバージョンへプロセスの中から要求を渡す。送信中はトランザクションを開かず、停止で中断した送信はやり直すので、同じタスクが 2 回以上届くことがある。App Engine は、外からの `X-AppEngine-*` ヘッダーと、名前に下線を含むヘッダーを取り除く。WSGI では両方が同じ名前になるためである。任意の URL へ送る HTTP ターゲットは拒否する。[対応 API と制限](../gcp-cloud-tasks.md)

Google Cloud Scheduler v1 は構成済みプロジェクトの owner を確認し、unix-cron の予定とタイムゾーンに従って、同じプロジェクトの Pub/Sub トピックへ公開するか、App Engine へ要求を渡す。宛先の種類ごとに 1 件ずつ実行し、失敗した実行は次の予定の前まで再試行する。シミュレーターが止まっていた間の予定は飛ばし、中断した実行だけを続ける。サービス アカウントは使わず、任意の URL へ送る HTTP ターゲットと、英語に似た形の予定は拒否する。[対応 API と制限](../gcp-cloud-scheduler.md)

Protocol/API subsetと制限は[README](../../README.md)。限定的なGoogle Cloud Storage/Azure Blob Storageを独立providerとして接続し、認証済みActorから固定project/account所有者へ写像する。[Cloud DNS](../acceptance/gcp-cloud-dns.md) は同じproject所有者の範囲でSRVを含むRRsetの変更と参照を提供する。所有者コンソールではSRVの追加・置換・削除を変更受領証と再読で確認する。SRVの優先度・重み・ポートは保存するが、名前解決や接続先の選択は行わない。[Cloud Trace v1](../gcp-trace.md) は固定projectの所有者にスパンの一括追記、traceの取得、期間指定の一覧を提供する。同じspan IDの観測もSQLiteに順序を保って保存し、公式SDK、Scalar、Google CloudコンソールのTrace explorerが同じデータを参照する。Trace explorer では、一覧のページや期間に含まれない保存済みトレースも、既知の16進IDで同じプロジェクトの `projects.traces.get` から読み取れる。一覧へ戻る際に元のページを再取得しない。AWS IAMの権限を継承せず、owner-onlyローカル認可と公式SDKの検証範囲は[マルチクラウドストレージ](../multicloud-storage.md)に記す。旧Python world/deploy/grading protocolは復活させず、必要なSSM/CFNの知識だけGoへ移行。問題取り込み・採点はTenkaCloud/Challenge責務とする。

Cloud Storage の JSON API は、Google の公式クライアント 2 種類を標準設定のまま受け付ける。オブジェクトのメタデータの変更、コピー、範囲を指定したダウンロード、再開できるアップロードを、ほかの操作と同じ所有者の認可、世代の条件、容量の上限で処理する。アップロードの途中の部分は SQLite に保存して容量に数え、開始した identity とバケットだけが続けられる。最後の部分を受け取ったトランザクションで初めてオブジェクトになる。ACL、IAM ポリシー、バケットの変更、結合、移動、バッチ要求は、対応していないものの名前を示して 501 で拒否する。[対応 API と制限](../gcp-storage.md)

[Cloud Storage の Configuration タブ](../gcp-console.md#bucket-configuration)は、ユーザーがタブを開いたときだけ、同じローカル認可の経路で選択バケットの既存の `buckets.get` を呼ぶ。名前とプロジェクト番号が一致する保存済みメタデータのみ表示する。画面や選択の変更後は古い応答を表示しない。設定変更や認可の追加はなく、既存の Objects タブと保存状態は変えない。

[App Engine コンソールのトラフィック分割](../gcp-appengine.md#console)は、固定プロジェクトの既存のローカル認可を使い、選択したサービスのバージョンに対する配分を既存の `services.patch` に渡す。送信前に保存値と稼働状態を読み直し、受領後は同じサービスの保存値を再読して確認する。未確認なら読み取りだけを再試行する。事前確認後の変更や停止を排除する原子的な条件はなく、実際の配信や段階移行を確認する機能ではない。

[Compute Engine のグローバル オペレーション](../gcp-catalog.md#console-and-api-reference)は、Google Cloud のサービスカタログで選択された固定プロジェクトの保存履歴を、既存の `globalOperations.list` と `get` で参照する。1 ページ最大 20 件とし、選んだ項目の詳細を再読する。保存された対象 URL は文字として表示し、リンクをたどらない。既存の認可や保存状態は変えず、リージョン・ゾーンのオペレーション、再実行、VM や通信の稼働確認は扱わない。

Google Compute の空の Cross-Site network は global scope の SQLite レコードとして扱う。名前と説明を保存し、変更、完了した operation、再試行用の応答を同じトランザクションで記録する。物理接続と wire group の要求は拒否する。[対応する操作](../coverage-assessment.md#cross-site-interconnect)

Google Compute の Private Service Connect は、チームの 1 プロジェクト内で接続の可否だけを決め、通信は一切中継しない。接続状態は消費者側の転送ルールにだけ保存し、サービス アタッチメントの `connectedEndpoints` は読み取り時にそこから組み立てる。承認・拒否リスト、接続上限、`reconcileConnections`、アタッチメントの削除による再判定は、変更と同じトランザクションで確定する。[状態と対象範囲](../gcp-catalog.md#private-service-connect)


Azure Blobの通常APIは `2023-11-03` に固定する。BlobのGET/HEADでは単一の `If-Modified-Since` を扱い、通常のGETには有界の単一範囲CRC64がある。明示的にネゴシエートした `2025-01-05` のGet Blobだけで、最大4 MiBの単一セグメントを構造化CRC64として返す。共通のローカル所有者・読み取り条件を適用し、通常の範囲チェックサムヘッダーと併用しない。それ以外の同バージョン操作やSDK全体の互換性は対象外。[Azure Blobの条件付き読み取りとチェックサムの詳細](../azure-blob.md#single-range-download-subset)。

[Azure Blob のコンソールダウンロード](../azure-blob.md#download-from-the-console)は、選択行の ETag を既存の Get Blob の `If-Match` に渡す。条件が満たされ、応答の ETag も一致した場合だけ内容を保存する。一致しなければ一覧の更新を案内し、条件なしで再試行しない。過去の版は取得せず、認可や保存状態は変えない。

[Azure Resource Manager のネットワーク セキュリティ グループ](../azure-catalog.md#console-and-api-reference)は、選択したグループの既存の `NetworkSecurityGroups_Get` 応答から保存済みカスタムルールだけを方向別・優先度順に表示する。元の JSON と既存の認可を維持し、未指定の値をワイルドカードにはしない。ルール編集、既定・有効ルールの計算、パケットの許可・拒否は追加しない。

[Azure Cosmos DB アカウントのリージョン設定](../azure-catalog.md#console-and-api-reference)の画面は、選択中のアカウントに対する既存の `DatabaseAccounts_Get` から、保存済みのリージョン名・フェールオーバー優先順位・ゾーン冗長設定だけを表示する。未設定の値を推定せず、実効リージョンの判定、フェールオーバー、データベース操作は行わない。
[Service Bus キューの配信設定](../azure-catalog.md#console-and-api-reference)の画面は、選択中のリソースグループ・名前空間・キューに対する既存の `Queues_Get` から、保存済みの7項目だけを表示する。未設定・無効・空文字は区別し、配信、転送、セッションやデータプレーンは再現しない。

[ARM テンプレートのデプロイ](../azure-catalog.md#arm-template-deployments)は、リソースグループへの増分デプロイだけを受け、テンプレートの各資源を直接の作成と同じ操作・所有者の判定・検査で書く。書く前の式・検査・名前探しは1つの予算（手数・文字・時間）で行い、超えたテンプレートは何も書かずに断る。`reference()` を使う本文と出力は別の予算で後から評価し、評価の間は SQLite の接続を持たない。validate と what-if は書き込みを試して巻き戻す。途中で失敗した時は、先に書いた資源を残す。secure の型で宣言したパラメーターと出力の値は、エラー文にも履歴にも残さない。資源の名前や普通の出力に使った値は、Azure と同じく残る。Azure RBAC、入れ子・リンクされたテンプレート、Complete モード、Key Vault 参照は無い。

CloudFormationのRef/GetAtt/Subはresource dependency graphを先にtopological sortし、forward referenceとcycleを識別する。リソースの論理名の辞書順に依存させない。DeleteStackはimmediate transactionを取得してからstack documentとownershipを読み、同じtransactionで削除する。遅延した旧stack IDの削除が、再利用された物理名の別stackを壊さない。

CloudFormation の DeleteStack は VM の終了を確認してから、スタックと同じトランザクションで該当する実行記録を削除する。通常停止時はプロセスの終了待ちが成功した UUID を保存する。終了記録がない旧版や強制終了後は、取得済みのリースと起動記録を照合し、元のホストで該当する UUID のプロセスが残っていないかを確認する。確認できない場合は削除を拒否する。[復旧手順](../cloudformation-rest.md)

CloudFormation の EC2 インスタンスは、同じスタックで宣言・所有する一つの VPC のサブネットとセキュリティグループにだけ配置できる。作成トランザクションの確定前に宣言、保存行、所有権を照合し、不整合はスタックもイベントも残さず拒否する。実際の VM の起動・準備完了の確認は従来どおりコミット後に行う。

任意の Battle VM 実行環境で、既存の capability resolve はチームの正規 DB に保存された `CREATE_COMPLETE` の Stack ID と EC2 所有権を、起動時の保持済みレシート・ready 記録・lease と照合する。起動コールバックは CloudFormation の確定を待たない。先に到達した resolve は 409 になり、後から再試行できる。seal と既存の NIC 認可は変わらない。この照合は新しい通信経路や RDS の動作を保証しない。

`--rds-private-postgres-topology` は認証付きの数値ループバックでだけ使える任意の設定検証。`Engine=postgres`、単独 DB インスタンス、明示的な `PubliclyAccessible=false` の `CreateDBInstance` / `ModifyDBInstance` / `RestoreDBInstanceFromDBSnapshot` を対象にする。通常の設定モードは変えない。既存の `rds` IAM 判定後、書き込みと同じ SQLite トランザクションで DB サブネットグループと現行のネイティブ EC2 所有行を照合する。初期の範囲は、Internet Gateway への接続や有効な外向き経路がない単一の IPv4 VPC、その VPC と同じ所有者に属する2つ以上の AZ のサブネット、および1〜5個の固有のセキュリティグループ。未知・別所有者・別 VPC の参照は書き込まない。これはその時点の設定検証であり、継続的な接続証明、SQL、バックエンド、ポート、エンドポイントの追加ではない。応答は引き続き `creating`。

RDS エンジンの DB インスタンスが返すパラメータグループ名とオプショングループ名は、保存済みの設定を示す。`CreateDBInstance`、`DescribeDBInstances`、`ModifyDBInstance`、`DeleteDBInstance` の応答では、実際に適用されたと誤認させないよう、任意項目の [`ParameterApplyStatus`](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DBParameterGroupStatus.html) と [オプショングループの `Status`](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_OptionGroupMembership.html) を返さない。旧 SQLite 行でも参照時は状態だけを省略し、保存行を書き換えない。認可済みの変更が確定する際は古い適用状態を取り除くが、指定していない設定やタグは保持する。DB インスタンスが `available` にならないこと（削除応答は `deleting`）、エンドポイントなし、セキュリティグループの状態、および共有する Aurora・Neptune・DocumentDB の応答は従来どおり。

RDS API で作る [Amazon RDS](../aws-rds.md) の DB インスタンスは、SQL エンジンが動かないので `available` にしない。`StopDBInstance` は、止めるものが無いのですぐに `stopped` にし、`StartDBInstance` または 7 日後の自動起動の後は `starting` のままにする。`RebootDBInstance` は `available` が前提なので、ライフサイクルを持つ Aurora・DocumentDB・Neptune のインスタンスだけが 3 秒間 `rebooting` になる。クラスターに属するインスタンスの停止・開始・DB スナップショットは拒否する。手動 DB スナップショットは設定だけを保持し、停止時と削除時のスナップショットは、その停止・削除と同じトランザクションで保存する。復元で作るインスタンスは `creating` のままで、内部の PostgreSQL は起動しない。内部の PostgreSQL が動いているインスタンスは、データを保存できないためスナップショットを拒否する。

CloudFormation のスタックは、`AWS::EC2::Instance` と同じスタックに限り、PostgreSQL の `AWS::RDS::DBInstance` を1つ持てる。エンジンは、そのスタックの仮想マシンの中で動く本物の PostgreSQL 15 にする。仮想マシンのネットワークには他のホストが無く、シミュレーターのプロセスはエンジンを持たないので、同じ仮想マシンの別のサービスとして、DB サブネットグループのアドレスで待ち受ける。仮想マシンは IMDSv2 のトークンを使ってリンクローカルアドレスの `/_simulator/database` から設定を1回だけ受け取り、接続を受け付けた PostgreSQL の版を報告する。報告を受けた時に、DB インスタンスを `available` にし、以後は設定を返さない。スタックは、この報告が無ければ `CREATE_COMPLETE` にならない。RDS API による停止・開始・再起動・変更・削除・スナップショットは拒否し、DB インスタンスはスタックだけが変更する。この順序と所有は `formal/RDSStackDatabase.tla` で確認する。

`DeletionProtection` は、行を消す唯一の関数 `deleteRow` で調べる。どの経路の削除も同じ所を通るので、最終スナップショットの保存や競合する変更とは同じトランザクションで決まる。CloudFormation は RDS のリソースを作らないので、スタックが持つ RDS のリソースは無い。インスタンスの名前の変更は、識別子・ARN・応答の ARN を1つの更新で書き換える。作成順の番号は変えないので、クラスターでの役割は残る。スナップショットは取得元の名前を保ち、作成時に決めて変わらない `DbiResourceId` で元のインスタンスとつながる。DB パラメーターグループは、利用者が変えた値だけを保存して返す。エンジンごとの既定値の一覧は持たないので、`Source` の `system` と `engine-default` は拒否し、値はどのデータベースにも適用しない。イベントは、操作と同じトランザクションで専用の表に書く。文言とカテゴリーは公式の一覧にあるものだけを使い、無い操作は記録しない。遷移の終わりのイベントは、その時刻を付けて保存し、時計が届くまで見せない。1つの Region に 1,000 件・14 日まで残す。

Linux/amd64 の非 root 運用者は、認証付き数値ループバックで [`--rds-owned-postgres-config`](rds-owned-workload.md) を個別に指定できる。既存の設定検証と、承認済み PostgreSQL バンドル・独立したピン・専用作業ディレクトリ・永続 SQLite を必須とし、Battle との併用は拒否する。起動時は構成を受け入れるだけで、既存の IAM とトポロジー検証を通り、所有権を確定した指定 DB の新規作成だけが内部実行の対象になる。API の応答形式は変えず、接続先・認証情報・稼働の保証やゲスト接続は提供しない。

CloudFormationのIAM判定は要求開始時のpolicy snapshotを使い、Createは生成対象ID（冪等retryは既存ID）、named Describe/Deleteは実際のStack ARNを評価する。DeleteのID解決と認可は同じwrite transaction内。全stackのDescribeにはglobal許可に加え各ARNの明示Denyも評価し、拒否時に部分Outputsを返さない。

IAMユーザーとアクセスキーの限定管理はアカウント共通のSQLite上に保持する。アクセスキーの保存状態はコンソールとIAM Queryで共有するが認証経路には接続しない。ローカルトークンの権限判定と、キーのメタデータは別の責務とする。個別製品や演習の設定はこの状態モデルに持ち込まない。公開操作と制限は[IAMガイド](../iam.md#ユーザーとアクセスキーのメタデータ)を参照。

IAMはglobal namespaceなので、自動Role名はStack固有IDとlogical IDから接尾辞を生成し64文字に収める。同名Stackの別リージョン作成を衝突させない。明示RoleNameはその名前を保持し、CAPABILITY_NAMED_IAMを必須とする。既存の保存済みphysical IDは読み出した値を使い、再計算・改名しない。[AWS IAM Role仕様](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-iam-role.html)、[CloudFormation action/resource対応](https://docs.aws.amazon.com/service-authorization/latest/reference/list_cloudformation.html)を参照。

S3 version history/public-access-blockはAWS layerのaws_s3_versions/aws_s3_configに保存する。current-object viewは既存coreのobjectsと共有し、history/current/null置換・marker除去を単一transactionで更新する。GET時の旧状態importもtransaction内。config XMLの読込/検証は共有DB transactionより前で行い、遅い本文送信で他操作の接続を塞がない。bucket削除はcurrentだけでなく全history/markersを確認。provider-neutral coreへS3 versioningの分岐を持ち込まない。[保存・IAM・quota詳細](../s3.md)。

S3のストレージクラスはAWS layerが版ごと・uploadごとに保存し、bucketのデフォルトは`aws_s3_config.default_storage_class`に置く（`STANDARD`か`INTELLIGENT_TIERING`、SQLiteのCHECK制約付き）。`PutObject`と`CreateMultipartUpload`は既存のIAM判定後、単一の`x-amz-storage-class`があればそれを、なければ同じwrite transaction内で読んだbucketのデフォルトを保存する。multipartは開始時に決めたクラスを結合まで保持する。デフォルトの変更は以後の省略時の書き込みだけに効き、既存の版とuploadは変えない。ListObjectsV2は現在のobjectとそのクラスを1つのtransactionで読む。既存DBには起動時に3列を`STANDARD`既定で追加する。provider中立coreにはクラスを持ち込まない。他のstorage class、`RestoreObject`、対象外の操作での当該ヘッダーは引き続き`NotImplemented`。クラスはラベルであり、別クラスへの移行やアクセス階層は再現しない。

バケットのライフサイクルルールは`aws_s3_config.lifecycle`にJSONで置き、AWS layerが起動時と1分ごとに、バケット単位のtransactionで期限切れのオブジェクトを`DeleteObject`と同じ関数で消す。読めない設定は記録に残し、ほかのバケットの処理を止めない。API、CloudFormation、期限の処理は同じ列を使う。

S3のチェックサム、ユーザーメタデータ、システムメタデータは、AWS layerが版ごと・uploadごとに1つのJSON列`attributes`へ、partのチェックサムは`aws_s3_parts.checksum`へ保存する。クライアントが送って照合できた値だけを保存し、以前のリリースの版や他サービスが書いた版には補わない。既存DBには起動時に空の既定値で列を追加し、provider中立coreには持ち込まない。`CopyObject`は読み込みと書き込みを、`DeleteObjects`は許可された全keyの削除を、それぞれ1つのwrite transactionで行う。権限はどちらもbucketやobjectの有無を読む前に判定し、`DeleteObjects`はkeyごとに判定する。[操作・制限の詳細](../s3.md#チェックサムとメタデータ)。

`GetObject`と`HeadObject`は既存のIAM判定とバージョン解決の後、`If-Match`の送信側文法に沿った空要素のないリストを検証し、選択した版に強いETagが1つでも一致すると条件を満たす。`*`の単独指定は従来どおり。不正な書式や一致なしは`412 PreconditionFailed`。版の参照処理、他の条件の優先順位、書き込みは変えない。

CloudFormationはservice RoleArnを受け付けず、呼出者のimmutable policy snapshotでStack ARNに加え全resource actionを事前確認する。SSM Put/DeleteParameter、IAM Create/DeleteRole・inline policy・指定managed policyのattach/detach・作成時TagRole、S3 Create/DeleteBucketと指定設定のPut actionを個別評価する。CAPABILITY_IAMは権限付与ではない。resource事前確認の拒否は変更を残さない。version履歴が残るbucketのDeleteStackはAPIエラーとなり、先行削除もrollbackする。非同期AWS lifecycle/Eventsとの同等性は主張しない。

EC2管理の既存IPv4サブネットは、正確なサブネットARNの `ec2:ModifySubnetAttribute` 権限で `MapPublicIpOnLaunch.Value` の真偽だけを保存できる。既存の型付きネットワーク行と親VPCの所有権を同じSQLiteトランザクションで確認し、CloudFormation側は変更しない。Consoleは同一ビューの `DescribeSubnets` で対象と値を検証してから成功を通知する。アドレス割り当て、実通信、ゲスト接続は含まない。

CFNのDependsOn文字列/配列をimplicit Ref/GetAtt/Subと統合して事前検証し、依存順で作成・逆順で削除する。inline Pythonはindex.pyのZIPへ変換し、native saveLambdaFunctionを同じtransactionで呼び出す。新しいresource typeのclaim namespaceは未対応旧readerのIAM fallbackに一致させず、未知kindはdefault処理で削除しない。旧binaryとのDB共有/downgradeはサポートしない。

Native IAMはAWS layerのrole/inline-policy tablesを所有し、信頼先とaggregate identityを同じSQLiteへ保存する。空roleはidentity policy rowを作らずimplicit Deny。旧JSON control APIのnative ownership検査と書込はAWS adapterの同一transaction内で行い、coreへAWS schemaを入れない。既存CFN roleはmetadata-only trustを保ちnativeへの暗黙移行をしない。[IAM](../iam.md)。 IAM コンソールと API リファレンスの GetRole は同じロールを表示し、STS は署名済み SDK リクエストに対して保存済みの信頼ポリシーを評価する。[STS](../sts-native.md) STS のロールで署名した S3 は、オブジェクトの読み書き・コピー・一覧・削除とバケットの一部の設定を受け、操作ごとにそのロールの IAM ポリシーで判定し、AWS Emulator には委譲しない。仮想マシンはメタデータからインスタンスのロールの一時認証情報を受け取り、同じ入口で AWS の API を呼ぶ。[インスタンスのロール](../ec2-instance-role.md)無いキーを読むと、一覧の許可があれば 404、無ければ 403 を返す。[署名した S3](native-s3-signed-role.md)

SDK bridgeはAWS layerの固定shimとrole-bound closureが所有し、runtimeにはAWS service/action、DB、tokenや問題IDを渡さない。guest stdoutのbounded JSON交換は権限の根拠ではなく、各native handlerでIAMを再評価する。S3は直接S3 handlerへdispatchし、bucket/keyがLambda protocol pathに似ていても別serviceへ解釈しない。

CloudFormation のホストは、スタックと個別の Lambda 呼び出しに結び付けた応答先をチームの SQLite に保存できる。ゲストの `cfnresponse.send` は WASI の固定交換経路で応答し、状態・期限・nonce を照合した書き込みが一度だけ成功する。ホストはゲスト呼び出しの前に transaction を閉じ、再起動後も確定した応答を読み出せる。応答の消費と記録の廃棄は、スタック側のチェックポイントと同一 transaction にできる。[コールバック仕様](../cloudformation-callbacks.md)

[カスタムリソースが書いた S3 の履歴](../cloudformation-callbacks.md#s3-versions-written-by-a-custom-resource)は、スタック作成時のバケットの世代と、S3 の各バージョンに対応する行の連番で追跡する。関数の実行ロールによる書き込みと、スタック ID、論理 ID、要求 ID の記録は同じ SQLite トランザクションで行う。キーと論理 ID の組ごとに最後の書き込みが成功した Delete 要求の削除マーカーであり、無関係な履歴がない場合に限り、ネイティブ資源の削除と同時に履歴を整理する。他の資源の削除が失敗した場合も履歴は残る。追跡を始める前の既存スタックにはこの処理を適用しない。

カスタムリソースのあるスタックは、ネイティブ資源を1つのトランザクションで作った後、裏のドライバーが関数を依存順に1つずつ呼ぶ。要求は関数を動かす前に保存する。再起動後は、届いた答えを使い、答えの無い Create は再送せずにロールバックし、Delete は新しい要求 ID で再送する。Create を受け取っていない関数には Delete を送らない。スタックの値は、解決しながら JSON のバイト数を合計で数え、4 MiB を超えたら作成を断るか巻き戻す([上限](../cloudformation-callbacks.md#limits-and-choices-of-the-simulator))。関数の HTTP は、同じプロセスに実在する REST API のステージだけに socket なしで届く。呼ばれた関数は、専用の3つ目の sandbox(128 MiB)で、自身の実行ロールで動き、HTTP は使えない。

CloudFormationのSSM値パラメータは生成済みStack ARNと全source GetParameters権限を検査後、同一read transactionで同region/nameのString値を取得する。入力keyとresolved valueを別に保存し、Ref/条件には値を渡す。native create前にread transactionを閉じ、以降のsource更新・削除で保存snapshotを更新しない。matching ClientRequestToken再送は既存Stack認可後、sourceを再取得しない。[対応範囲](../cloudformation-ssm-parameters.md)。

CFNの[native IAM role/profile構成](../cloudformation-iam-profiles.md)はactive profile参照または新規zero-inline role形で選択する。従来の1-inline metadata-only roleと保存済legacy stackは暗黙移行しない。canonical external roleの認可・generation確認・作成は同一write transaction内で行う。保存したgeneration/fingerprintと最後のevent/history書込後のretirement・child不在を照合し、drift・外部依存・ignored writeで全体をrollbackする。profile CFN対応はEC2/SSM実行や元Battle対応を意味しない。


### Amazon ECR

Rust 版の AWS カタログでは、`DeleteRepository` の認可後、削除と同じトランザクション内で対象の ARN に属するイメージを確認します。イメージが残っていて `force` が未指定または `false` の場合は `RepositoryNotEmptyException` を返し、リポジトリを保持します。`force: true` の場合は既存の外部キーとトリガーで関連レコードを削除します。

Rust 版は、`GetAuthorizationToken`、`ListImages`、`DescribeImages`、`BatchGetImage`、`BatchDeleteImage` と、`docker push` と `docker pull` が使うレジストリのプロトコル（`/v2/`）を Go 版と同じ答えと同じ保存形式で提供します。パスワードは署名した要求にだけ発行し、発行したリージョンで 12 時間有効です。要求のたびに、ロールがその時点で持つ権限を確認します。レジストリは `Host` が `<account>.dkr.ecr.<region>.amazonaws.com` の要求に応答します。公開リスナーが応答するのは `--unsafe-no-auth` のときだけです。Rust 版の仮想マシン向けのリスナーは、レジストリへの要求をまだ扱いません。そのため、仮想マシンの中からは使えません。1 つの要求に複数のバイト範囲がある場合、Rust 版はレイヤー全体を返します。コンソールのタグの上書き設定（`/_simulator/v1/ecr/tag-mutability`）は、Go 版と同じく、ログインを使うループバックのリスナーだけが提供します。

CloudFormation の `AWS::ECR::Repository` と ECR API は同じリポジトリを使う。`Ref` は名前を返し、`Fn::GetAtt` で `Arn` と `RepositoryUri` を取得できる。`RepositoryName` を省くとスタックが名前を付ける。ほかに `Tags`、`ImageTagMutability`、`ImageScanningConfiguration.ScanOnPush`（設定の保存のみ）、`EmptyOnDelete` を受け付ける。イメージが残っている場合、スタックの削除には `EmptyOnDelete` が `true` であること、API の `DeleteRepository` には `force` が `true` であることが必要になる。

[Battle バンドル](../../test/battle/README.md)を新しい `offline_web.py` で作り直し、AWS CLI と Docker が使える仮想マシンを起動する。次の例では東京リージョンに `team/app` を作っておき、仮想マシン内にある `app:v1` を送る。`uri` はスタックから取得した `RepositoryUri` に合わせる。

```sh
uri=000000000000.dkr.ecr.ap-northeast-1.amazonaws.com/team/app
aws ecr get-login-password --region ap-northeast-1 | docker login --username AWS --password-stdin "${uri%%/*}"
docker tag app:v1 "$uri:v1"
docker push "$uri:v1"
aws ecr describe-images --region ap-northeast-1 --repository-name team/app
docker pull "$uri:v1"
```

インスタンスロールには `ecr:GetAuthorizationToken` を `*` に対して許可する。レジストリは操作ごとに対象リポジトリの ARN と、発行元ロールの現在の権限を照合する。

| 操作 | リポジトリに対して許可するアクション |
|---|---|
| 送信 | `ecr:BatchCheckLayerAvailability`、`ecr:InitiateLayerUpload`、`ecr:UploadLayerPart`、`ecr:CompleteLayerUpload`、`ecr:PutImage`、既存のマニフェストを調べる場合は `ecr:BatchGetImage` |
| 取得 | `ecr:BatchGetImage`、`ecr:GetDownloadUrlForLayer` |
| 一覧・詳細・削除 | 呼び出す API に応じて `ecr:ListImages`、`ecr:DescribeImages`、`ecr:BatchDeleteImage` |

仮想マシンのプロキシは `<アカウント>.dkr.ecr.<リージョン>.amazonaws.com` への要求を `169.254.169.254` の Simulator に流す。起動の録画中は AWS への呼び出しを記録して 403 を返す。パスワードは発行したリージョンで 12 時間有効で、ロールの削除や Simulator の再起動で使えなくなる。仮想マシンから管理者のパスワードは使えない。

Docker と OCI のレイヤーは分割して SQLite に書き、受信した全体の SHA-256 が指定されたダイジェストと一致したらリポジトリに紐付ける。マニフェストも受信したバイト列からダイジェストを計算する。同じレイヤーや同じマニフェストはリポジトリをまたいで共有する。転送中のデータを含む合計が Simulator ごとに 4 GiB（状態ファイルがなければ 512 MiB）を超える書き込みは拒否する。レイヤーの転送とマニフェストの登録には Docker のレジストリ API を使う。SDK のレイヤー操作と `PutImage`、イメージのスキャンや実行には対応しない。

### AWS 署名サービス別の接続先

[サービス別ルーティング](../aws-service-routing.md)は認証付きの単独起動で明示的に有効にする。AWS プロバイダーがローカルの SigV4 署名とプロトコルを検証し、署名対象サービスごとに起動時の設定を適用する。未指定時の動作は従来どおり。既定ではローカル運営者の要求だけを別プロセスの AWS Emulator に委譲できる。転送先は専用ディレクトリのポート番号から決まる `127.0.0.1` の HTTPS に固定し、そこで生成された CA とテスト用認証情報を使う。転送エラー時は処理を終了する。データの複製やフォールバック、別プロセス内部の呼び出しの転送は行わない。

委譲したサービスの要求は、操作の種類を問わず転送する。操作、引数、エラーの判定は委譲先が行い、S3 のオブジェクトはメモリにためずに中継する。Tenka が内容を読むのは、一部の操作を補う `cloudformation`、`cognito-idp`、`sts`、`wafv2` だけである。この 4 つは、操作名を書ける場所が 2 か所あると確認をすり抜けられるため、クエリのない `/` への POST に限る。S3 以外の署名つきの要求のパスが、サインインのページやトークンの発行先と同じ形のときは、ユーザープールへの要求と同じく、プールの変更が終わるまで待つ。委譲先が署名のサービスを知らなければ、プールが答えるためである。

運営者のコンソールは、委譲したサービスのリソースを読み取り専用で一覧する。[照合に使う識別子](../aws-service-routing.md#see-delegated-resources-in-the-console)がリソースと合わない応答は、空の一覧ではなくエラーにする。CloudFormation の一覧は、AWS Emulator と Tenka が分担するスタックを別の要求が使っている間は待つ。ユーザープールの一覧は、サインインがプールを一時的に変えている間は待つ。その待ちが一覧の期限の 25 秒を超えたときだけ HTTP 503 を返す。読み始めてから期限を超えたときは HTTP 502 を返す。

委譲先の CloudFormation が S3 のテンプレートから他サービスを直接呼ぶ場合、[専用ビルド手順](../../tools/aws-emulator-provider/)で同じ AWS Emulator プロセスに IAM の管理ポリシー、ソフトウェア MFA 設定、版とハッシュを固定した公開 Lambda レイヤーを追加できる。このビルドは任意で、通常の Go バイナリにビルドツールや追加プロセスへの依存を加えない。SDK 署名、スタック、作成したリソースの所有者は変更しない。

AWS Emulator の Lambda 関数は、ユーザープールのドメインの名前に接続できない。同じ処理は Cognito の API のホストが `/<ドメイン>/oauth2/…` で受け付ける。Tenka の Node.js レイヤーは、ランタイムがドメイン宛ての `/oauth2/token` と `/oauth2/revoke` を拒否した場合に限り、この URL へ送り直す。ランタイムはこの要求の `Authorization` ヘッダーを落とすため、クライアントシークレットは本文で送る必要があり、`/oauth2/userInfo` は対象にしない。[仕様](../aws-service-routing.md#token-endpoints-of-user-pool-domains)

AWS Emulator の Lambda 関数がエミュレーターの外へ送る HTTPS 要求は、運営者が `--aws-lambda-host` で選んだホストに限り、Tenka が関数の代わりに送る。本体は外部のクラウドを呼び出さないという原則の例外であり、既定では何も選ばれていない。例外は[エミュレーターだけを知る起動スクリプト](../aws-service-routing.md#a-start-script-that-knows-only-the-emulator)で、公開ホストをすべて選び、そのことを起動時に表示する。送り先は、`direct` を指定した場合は実際のホスト、`https://127.0.0.1:<ポート>` を指定した場合はローカルのサービスになる。ワイルドカードは、公開ホストすべてを表す `*=direct` だけを受け付ける。AWS の名前、合成 Entra が応答する名前、インターネットから到達できないアドレスとこの計算機のアドレスは、`*=direct` に含めない。Tenka は要求ごとにホストを照合し、リダイレクトを追わない。変更を伴う要求を2回送ることもない。関数の身元は、関数が書いた値ではなく SQS が記録した送信者から決める。関数がほかの関数の要求や応答を読めないことは、エミュレーターのキューとバケットのポリシーで保証し、関数のロールは変更しない。Tenka が担当する CodeBuild への要求も同じ経路で受け取り、関数のロールに権限があるかをエミュレーターの IAM に確かめてから処理する。`--entra-directory` を指定すると、`graph.microsoft.com` と `login.microsoftonline.com` への要求を合成 Entra に送る。宛先と CA は接続ごとにディレクトリから読むため、起動の順序を問わない。対象は Node.js の関数とコンテナビルドである。合成 Entra が動いていない間は失敗させ、実際のホストには送らない。コンテナイメージの関数にネットワークを与えた場合も、この 2 つのホスト名はコンテナ内で無効にする。[仕様](../aws-service-routing.md#let-functions-reach-selected-hosts)

AWS Emulator は、コンテナイメージの Lambda 関数を作れるが実行できない。運営者が `--aws-lambda-engine` を指定した場合に限り、Tenka がローカルのコンテナでイメージを実行する。指定しない限り Go バイナリはコンテナを起動しない。例外は[エミュレーターだけを知る起動スクリプト](../aws-service-routing.md#a-start-script-that-knows-only-the-emulator)で、`docker` が応答すればこれを自動で選び、起動時に表示する。関数、ロール、ログ、呼び出し、タイムアウトは AWS Emulator が管理する。Tenka はスタックのテンプレートで、イメージの部分だけを小さな Node.js 関数に置き換える。この関数がイベントを上記の SQS の経路で Tenka に渡し、応答を返す。実行するイメージは、SQS が記録した送信者の関数を AWS Emulator に問い合わせ、そのコードの1行目とロールから決める。関数のコードを更新できる権限がなければ、別のイメージは選べない。関数が渡した認証情報は、同じ関数のものであることを STS に確かめてからコンテナに渡す。コンテナは特権、書き込めるルート、ホストのポート、エンジンのソケットを持たず、シミュレーターとはエンジンのコマンドの標準入出力だけで通信する。AWS SDK が既定で使う、関数のリージョンのサービス（Amazon S3 を除く）とグローバルなサービスの名前の大半は、コンテナ内でシミュレーターに向ける。`AWS_ENDPOINT_URL` を使わないプログラムの要求が、実際の AWS に届かないようにするためである。Tenka は、名前と署名のサービスとリージョンが一致する要求だけを受け付ける。イメージは AWS Emulator の ECR から読み、ダイジェストを照合してからエンジンに渡す。外部のレジストリからは取得しない。[仕様](../aws-service-routing.md#run-functions-with-a-container-image)

AWS Emulator がコンテナの中で動く場合、関数 URL とコンテナレジストリの応答にあるアドレスは、ホストでは誰も待ち受けていない。`--aws-sdk-dir` を指定すると、Tenka が応答からアドレスを読み、同じポートを 127.0.0.1 だけで待ち受けて、エミュレーターに渡す。使用中のポートは奪わない。認証と認可はエミュレーターが判断する。[仕様](../aws-service-routing.md#addresses-of-function-urls-and-of-the-registry)

S3 の委譲経路はバケットの暗号化設定の読み取りとオブジェクトの分割アップロードを扱う。HTTP メソッド、パス、クエリと省略可能な操作名を照合する。開始、各パートの転送、完了、中止には同じサービス設定とリクエスト単位の上限を適用する。アップロード ID、パート、完成したオブジェクトは委譲先が一貫して管理する。

Application Auto Scaling と CodePipeline は署名のサービス名と AWS JSON 1.1 の操作名を照合して委譲する。CloudFormation と同じ委譲先を指定すると、スタックが作成した対象を同じ SDK 接続先から照会できる。

CloudFormation のリソース拡張は、新規ユーザープールだけを含むインラインテンプレートでソフトウェアトークンの MFA を扱う。委譲先で作成したスタックとプールの対応を検証し、クライアントがまだ存在しない場合に限り、同じ委譲先の Cognito へ設定を書き込む。MFA モードと有効な要素の読み戻しが完了するまで、同じルーターの Cognito 要求は待機する。検証に失敗した場合は、作成したスタックの ID を使って削除を要求する。管理範囲は単一プロセスの生存期間に限られる。

`sts.assumed-roles=aws-emulator` は STS と IAM の委譲先が同じ場合に利用できる。発行を確認した一時認証情報のダイジェストと有効期限だけを記録する。ロールの署名付き要求をそのまま発行元に渡し、発行元で署名と権限を検証する。運営者への切り替えや別のサービス所有者への転送は許可しない。例外は Tenka が担当する CodeBuild で、このときは要求が発行元に届かない。Tenka は、メモリに保持したセッションの鍵で署名を検証し、操作の対象になるプロジェクトごとにロールの権限を AWS Emulator の IAM へ問い合わせてから、運営者の要求と同じ処理で応答する。権限の問い合わせはロールのポリシーだけを評価するので、セッションポリシー、タグ、MFA を付けて発行されたセッションは拒否する。問い合わせには、リージョン、ロールとそのタグ、セッション、時刻など、要求から分かる条件キーを渡す。その操作に当てはまる文が、Tenka の知らない条件キーに依存する場合も拒否する。

`--aws-sdk-dir` が生成する一時プロファイルは S3 のパス形式とペイロード署名を有効にする。任意のチェックサムによるストリーミングを避けるため `request_checksum_calculation = when_required` を指定する。利用者が指定したチェックサムと必須のチェックサムは維持する。

[CloudFront の閲覧用ポート](../aws-service-routing.md#loopback-cloudfront-viewers) はコンテナ内で発行した配信先をホストから開くための機能である。使い捨ての SDK プロファイルで明示的に有効化し、署名付きの配信一覧取得と閲覧用の HTTPS 通信を分離する。対象は S3 オリジンだけを持つ有効な配信の数値ループバックに限定する。オリジンへのアクセスを判定するのは委譲先の CloudFront であり、一覧取得に失敗したら閲覧用ポートを閉じる。`AWS::CloudFront::Distribution` の作成を Tenka に任せると、委譲先の配信に [ポートを含まないドメイン名](../aws-service-routing.md#names-of-distributions) を付け、ブラウザー用の入口とビルドのコンテナから開けるようにする。配信の設定と応答は委譲先のものをそのまま使う。

### Detached native EC2 security group rule configuration

Rules of native security groups are catalog rows whose parent is the group, one for each
source. Deleting the group deletes them in the same transaction. SDK and Console share EC2 Query `DescribeSecurityGroups`
readback. This separate detached state never modifies CloudFormation-owned
ingress or feeds live network/instance attachment decisions. See the
[security group rules](../ec2-vpc-security-group-rules.md).

The local SimpleDB Query reference also offers explicit PutAttributes and
DeleteDomain practice examples. Put replaces one named attribute; whole-domain
cleanup must target only a disposable domain owned by the caller.

The PCS cluster panel uses `UpdateComputeNodeGroup` to change the maximum instance count and verifies both scaling bounds with `GetComputeNodeGroup`. [PCS queue associations](../pcs-queue-associations.md) resolve local group IDs in the same persisted cluster and Region inside queue write transactions. Group deletion checks referring queues in its deletion transaction. Cluster, group and queue updates record the client token and request fingerprint in the same transaction as the resource. A retry within 24 hours returns current state after authorization without repeating the write. PCS IAM uses the official action/resource table, including wildcard-only actions. Parent and child checks share the existing request-scoped policy evaluator; a missing snapshot refuses the compound operation. New child ARNs include the cluster ID. Earlier flat rows are not migrated; exact canonical aliases resolve their tag operations and their IAM grants use only canonical targets derived from the actual persisted parent. These records are configuration metadata: a resource created now is `CREATING` for a simulator interval on the engine clock and `ACTIVE` afterwards, and a group or queue is admitted only into an `ACTIVE` cluster. Rows saved by an earlier release carry no lifecycle mark: they stay `CREATING`, admit nothing, do not count against the one-`CREATING`-cluster limit, and keep reads, tags, deletion and empty-list queue detachment. A cluster whose `slurmRest` mode is `STANDARD` serves [a subset of the Slurm REST API](../aws-pcs.md#jobs-through-the-slurm-rest-api) on the ordinary authenticated listener, below `/_pcs/{region}/{cluster ID}/slurm/` and, for the oldest such cluster, below `/slurm/`. It opens no port and makes no key: every request needs the access token or console session of the simulator and `pcs:RegisterComputeNodeGroupInstance` on the cluster. A worker runs the submitted Python scripts one at a time in the interpreter that AWS Batch and Amazon ECS share; waiting jobs survive a restart, and a job that was running is lost. No Slurm daemon and no instance is supplied.


### Application Load Balancer placement

The compiled Elastic Load Balancing Console reads four native Query/XML
Describe operations for the selected region and signed-in exercise identity.
It verifies an updated Lambda target group's health check path with a fresh
read of its ARN. A lost response leaves the update unresolved until a new
native read. Owner and peer team processes keep separate ELB and EC2 state.


The AWS regional ALB store resolves an authorized create against EC2-managed
subnets and security groups in the team database. The selected subnets must
share one VPC and use distinct local zones. One SQLite transaction stores the
ALB and its references. EC2 enforces those dependencies until ALB deletion.
Older ALBs retain their original ID-only representation. The placement describes
configuration for the local HTTP exercise. A stack can declare the same load balancer
with its own subnets and groups, and register its virtual machine as the target.
Requests and health checks then use the channel of the public ports of the machine,
but the security groups decide by the interface of the load balancer: its address in
the subnet and its groups. [ELB guide](../elb.md#instance-targets)

The embedded Scalar reference submits ELBv2 Query forms to the regional AWS
endpoint. The signed-in team and its existing IAM policy govern each request.
Users can supply the subnet IDs and ARNs returned by their own simulator.
### CloudWatch custom metric samples

AWS Query `PutMetricData` records a bounded batch of raw numeric samples in the team's SQLite database. `GetMetricStatistics` groups retained observations by region, namespace, metric name, dimension set, unit and time bucket. Both operations use the existing authenticated actor and evaluate their separate IAM actions. Only a committed write prunes expired samples from the addressed region and namespace. The SDK uses the shared AWS root with the `monitoring` signing name. [Supported limits and retention](../cloudwatch-metrics.md)

CloudWatch metric alarms store one standard-resolution metric configuration and evaluate its matching actual samples from the last completed UTC minute. Native PutMetricAlarm/DescribeAlarms/DeleteAlarms use exact alarm ARN permissions (unnamed lists require `*`); the existing sample/statistics calls keep wildcard permissions. Accepted metric writes and their derived alarm updates commit together. Alarm reads and store startup also evaluate using a captured local clock; this is opportunistic local evaluation, not AWS background scheduling or its extended missing-data lookback. No alarm actions are delivered. [Alarm contract and limitations](../cloudwatch-metrics.md#local-metric-alarms)


The CloudWatch alarm console reads the configured series and evaluation minute through the native monitoring Query endpoint. The authenticated API reference uses the same endpoint for its five metric and alarm examples. CloudWatch Logs events remain independently sourced.

Lambda関数の出力は、5つの起動経路（Invoke、API Gateway、Elastic Load Balancing、EventBridge Schedulerなどの内部実行、CloudFormationのカスタムリソース）が共有する`runFunction`が、実行の終了後に1つのtransactionでCloudWatch Logsへ書く。権限は保存済みのexecution roleだけで評価し、呼び出し元の識別情報を使わない。書き込みの失敗は関数の応答を変えない。関数が使える量には上限を設け、古い出力から消す。保存期間は`aws_logs_retention`に置き、起動時と1分ごとに期限切れのイベントを消す。ロググループを削除すると外部キーで保存期間も消える。

### Local Amplify applications

The regional Cloudscape **Applications** pane uses the existing Amplify REST JSON `ListApps` and `GetApp` bindings, only for an authenticated operator selecting the local owner on numeric loopback. It projects selected app identity and configuration flags from the same native SQLite-backed resources used by SDK and Scalar calls. The pane does not grant authorization, write resources, display environment variables or credentials, or run a build, hosted site or deployment. [Console scope](../console.md#aws-amplify)

### Local Kinesis Data Streams configuration

The regional Cloudscape **Data streams** view uses the existing Kinesis JSON 1.1 `ListStreams` and `DescribeStreamSummary` bindings over authenticated numeric loopback. The view checks the exact native descriptor and uses an ARN from the current list before reading the saved configuration in the same SQLite state. The stream detail also offers the local record panel when the served descriptor exposes its four native operations. Each request uses the current regional principal and verified stream ARN.

### Kinesis Data Streams records

The Kinesis 2013-12-02 JSON endpoint accepts six shard and record operations in addition to its stream configuration APIs. Each request authorizes the exact stream ARN. A SQLite sequence orders committed records across concurrent writers. The stable stream creation identity and a database-owned signing key bind five-minute continuations to the stream, Region and operation. Retention changes retire expired rows in the stream transaction. Stream deletion retires its records in the same commit. The console, SDK and local Scalar reference use these native operations. [Workflow and limits](../kinesis-data-streams.md)

### Local Kinesis video fragments

The AWS provider stores finite AVC/Matroska fragments in the same SQLite database as their stream. Each receipt binds the stream incarnation, fragment number, cursor, times and media bytes. The data endpoint comes from the accepted numeric-loopback socket. The standalone binary validates the container and emits original encoded frames with Kinesis metadata. Decoding and the producer SDK run in the client. [Media scope](../kinesis-video-media.md)

Web ACL は REST ステージと Application Load Balancer を守る。関連付けは種類ごとの表に置き、ステージは関連付けがある間は消せず、ロードバランサーは関連付けと一緒に消える。レートベースのルールは、10 秒ごとの枠と接続元アドレスごとに要求数を SQLite に数え、終わった枠だけで次の 10 秒の扱いを決める。ルールを変えると数え直し、最長の期間を過ぎた枠は消す。[数え方と権限](../wafv2.md#rate-based-rules)

CloudFormation はリージョン内の Web ACL と、REST ステージまたは Application Load Balancer への関連付けを WAFv2 API と同じ SQLite トランザクションで作成する。削除時は、名前と ID が同じ ACL であることと関連付けの所有権を検証し、今の LockToken で消すので、作成後に規則を変えた ACL も消える。[対応するプロパティと削除条件](../wafv2.md#cloudformation)

Google Cloud の Compute v1 は、公開された Dedicated Interconnect 拠点と Cross-Cloud Interconnect 対向拠点の対応を、認証済みプロジェクトの読み取り専用ディレクトリで提供する。チーム別のカーソルと URL を使い、物理回線を注文する操作は扱わない。[データの出典と対象範囲](../gcp-interconnect-locations.md)

The AWS Cloud Map HTTP service registry keeps namespace and service ownership in the regional catalog. The instance rows, discovery revision, idempotency receipts, and terminal operation records commit with their parent counters in the same team database. Each native operation captures a single IAM decision snapshot. Custom health observations use the stored transition time, including after restart. See [the service contract](../cloud-map.md).

Firehose の `--firehose-s3-delivery` は、ストリーム作成時に同一チームの IAM ロールと S3 バケットの世代を固定する。レコード受付を SQLite に保存し、容量または時間の条件を満たすとバイト列を受付順に結合する。既存の S3 バージョン書き込みとバッファの削除は同一トランザクションで完了する。[配送仕様](../firehose-delivery.md)

### AWS Billing Conductor の料金設定

料金プランと既存の顧客ルールは同じ SQLite に保存する。複数ルールの関連付けは一つの IAM 判定スナップショットを使い、所属・プランのルール数・各ルールの関連プラン数を同じトランザクションで公開する。既存のルールは関連付けるまで件数 0 のまま読み取れる。請求グループと固定額の明細を実 Organizations の世代に結び付け、当月の対象となる CUR 観測と料金プランからグループの訓練用 USD を計算する。[操作と検証範囲](../billing-conductor-pricing.md)

### Amazon Q Developer in chat applications のローカル通知

Amazon Q Developer in chat applications（旧 AWS Chatbot）は Amazon Chime Webhook、Slack チャンネル、Microsoft Teams チャンネルの構成と、カスタムアクションおよびその関連付けを保存し、外部のチャットには何も送らない。ネイティブ SNS が `Publish` を記録するとき、同じトランザクションで、そのトピック ARN を `SnsTopicArns` に持つ構成ごとに受信記録を残す。発行が失敗すれば記録も残らない。受信記録はメッセージの写しを持つため、トピックを削除しても残る。構成ごとに新しい 100 件を保持し、全体で 64 MiB を超える発行は `LimitExceededException` で拒否する。チームのオペレーターは `/_simulator/v1/chatbot/sink/{chime-webhook、slack-channel、ms-teams-channel のいずれか}/{ConfigurationName}/notifications` で保持分を読める。構成の作成と更新は `IamRoleArn` に対する `iam:PassRole` を、タグ付きの作成は `chatbot:TagResource` を検査する。Slack のワークスペースと Teams のチームは外部の OAuth 認可を行わず、オペレーターが `--chatbot-workspaces-file` で宣言した合成データだけを使う。宣言のない場所への構成の作成は `InvalidRequestException` で拒否する。ガードレールポリシーは ARN を保存するだけで、コマンドを実行しないため評価しない。関連付けは外部キーで構成とカスタムアクションに結び、どちらかを削除すれば消える。チャット利用者の ID と認可の削除は 501 を返す。[構成とローカル受信先](../aws-chatbot.md)

### Resource Explorer の検索

Resource Explorer の `Search` と `ListResources` は、リクエスト時に同じ SQLite の読み取りトランザクションで保存済みのカタログリソースを読み、インデックスの Region と種別（LOCAL は自 Region、AGGREGATOR はインデックスを持つ全 Region、グローバルリソースはどちらにも含む）とビューのフィルターを適用して返す。バックグラウンドの索引付けはなく、存在しないリソースは返さない。クエリは文書化した部分集合（`service:`、`region:`、`resourcetype:`、`accountid:`、`id:`、`tag:`、`tag.key:`、`tag.value:`、否定、前方一致）だけを受け付け、自由入力のキーワードなど範囲外は `ValidationException` で拒否し、空や部分的な結果を返さない。S3 バケット、DynamoDB テーブル、IAM ロール・カスタマー管理ポリシー・インスタンスプロファイル、EC2 のネットワークリソース、Lambda 関数、SQS、SNS、KMS、Secrets Manager、CloudWatch Logs、Systems Manager、ALB、Route 53、CloudFront、API Gateway、CloudFormation、Cognito、CloudWatch アラーム、WAF など独自ストアを持つサービスのリソースも、同じ読み取りトランザクションで各サービスのテーブルから読み、公式のサポート対象リソースタイプ名で返す。結果はカタログ行の作成順、続いてネイティブリソースの ARN 順で、ページトークンはカタログ行のシーケンスまたはネイティブリソースの ARN の後から続ける。EC2 インスタンスや子オブジェクトなどは対象外である。認可はビューに対する `resource-explorer-2:Search` を読み取り前に評価する。[範囲と構文](../aws-resource-explorer.md)

### Serverless Application Repository のバージョン

AWS catalog は SAR のアプリケーション行に加え、SQLite の `aws_sar_versions` にアプリケーションごとのバージョンを保存する。`CreateApplication` は最初のバージョンを同じトランザクションで作成し、`CreateApplicationVersion` は SemVer と JSON/YAML の `TemplateBody` を検証してから `ParameterDefinitions` と `RequiredCapabilities` を導出し、本文とともに保存する（本文を返す操作はない）。解釈できないテンプレート、S3 URL、重複バージョン、上限超過は何も保存せず拒否する。アプリケーション削除はバージョンを連鎖削除する。`CreateCloudFormationTemplate` は、1 つのバージョンを 1 時間だけ指すテンプレートを catalog の行として保存し、`TemplateUrl` を返す。作成時に、ローカルの CloudFormation の `ValidateTemplate` と `CreateStack` が共有する宣言の検査（`catalog.Config.StackTemplate`）を同じトランザクションで通し、SAM の `Transform` のように配備できないものは理由を付けて拒否し、何も保存しない。この URL は予約名 `simulator.invalid` の下にあり、HTTP では応答しない。ローカルの `CreateStack` と `ValidateTemplate` だけが `TemplateURL` として受け取り、`catalog.ServerlessRepoTemplate` で本文に解決する。ほかの `TemplateURL` は拒否する。CloudFormation を別のバックエンドに振り向けた構成では、URL を読めないためテンプレートを作らない。シミュレーターの CloudFormation には change set がないため、`CreateCloudFormationChangeSet` は 501 のままで、実在しない識別子は返さない。[範囲と制限](../aws-serverlessrepo.md)

SAR のバージョンは、テンプレートの `AWS::Serverless::Application` のうち `Location` が `ApplicationId` と `SemanticVersion` だけを持つものを、作成時にネストされたアプリケーションとして `aws_sar_versions.dependencies` に保存する（論理 ID 順、重複は 1 件）。`ListApplicationDependencies` はこれを読み取り、`Location` が読めない形（組み込み関数を含む）のテンプレートはバージョン作成時に拒否する。旧リリースが保存したバージョンには記録がないため、空一覧ではなく `BadRequestException` を返す。`UnshareApplication` は、チームの Organizations 台帳でそのアカウントが対象組織の有効な管理アカウントである場合だけ、保存済みポリシーの `PrincipalOrgIDs` から組織を外し（組織がなくなった文は削除する）、`aws_sar_unshared` に記録する。記録した組織を含むポリシーはその後 `PutApplicationPolicy` で拒否する（AWS の文書のとおり再共有できない）。どちらもアプリケーションの削除で消える。[範囲と制限](../aws-serverlessrepo.md)

### Resilience Hub のアプリケーションバージョン

AWS catalog は Resilience Hub のポリシー行とアプリケーション行に加え、SQLite の `aws_resiliencehub_versions` にアプリケーションごとのドラフト（identifier 0）と公開済みバージョン（1 から連番）を保存する。`PutDraftAppVersionTemplate` は API リファレンスが列挙するメンバーだけを持つ JSON のトポロジーテンプレートを検証してそのまま保存し、`PublishAppVersion` は同じ書き込みトランザクションの中でドラフトと次の番号を読んで不変のコピーを作る。認可はアプリケーション ARN に対して参照より先に行い、認可後に削除・置換されたアプリケーションへは書き込まない。アプリケーション削除はバージョンと評価を連鎖削除する。AWS の評価（assessment）は実リソースの構成と非公開の規則から RTO/RPO を推定する処理なので模倣しない。`StartAppAssessment` は保存済みの公開バージョンとポリシーに、文書化したシミュレーター独自の少数の規則を適用し、結果の文と規則 ID に AWS の推定ではないことを明記する。規則が扱えない部分は `NotApplicable` とし、満たしたとは報告しない。[操作と制限](../aws-resilience-hub.md)

### Well-Architected workload reviews

The AWS catalog binds regional custom lens ARNs and its existing workload rows in SQLite. Import validates the supplied schema and ordered risk rules, publication enables attachment, and each answer updates its workload risk counts inside the same transaction. A milestone copies the historical workload, lens definition and answers. Later edits, disassociation and lens removal preserve that copy. Disassociation moves the current review to a bounded detached store in the same transaction, outside active risk calculations. Reattaching the same lens restores it. [Scope and API workflow](../wellarchitected-custom-lenses.md)

### AWS Service Catalog のプロビジョニング

AWS カタログはポートフォリオを従来どおり汎用行に残し、プロダクト、バージョン（プロビジョニングアーティファクト）、プリンシパルとプロダクトの関連付け、プロビジョニング済みプロダクトとレコードを SQLite の `aws_sc_*` テーブルに保存する。バージョンのテンプレートは同じリージョンのローカル S3 オブジェクト（`LoadTemplateFromURL`、51,200 バイト以下）を作成時に複製し、ローカル CloudFormation で検証する。`ProvisionProduct` は予約（`UNDER_CHANGE`）、呼び出し元自身の IAM ポリシーによるローカル CloudFormation スタックの作成、結果の記録という 3 段階で動き、スタック作成中はトランザクションを保持しない。途中でプロセスが止まった予約は読み取り時に `ERROR` として報告し、終了で削除できる。起動パスがない呼び出し元、無効または非推奨のバージョン、`AWS::EC2::Instance` を含むテンプレートは拒否し、制約、共有、TagOptions、出力取得などは 501 のままとする。[範囲と制限](../aws-service-catalog.md)

### re:Post Private のアクセス記録

AWS カタログは re:Post Private のスペースとチャンネルの行に、管理者 (`userAdmins`)、スペースのロール (`roles`)、チャンネルのロール (`channelRoles`) を保存します。変更は行の世代を比較する同一トランザクションで書かれ、スペースの削除で一緒に消え、再起動後も残り、リージョンごとに独立します。管理 API はスペース ARN に対する IAM 評価で認可します。サービス認可リファレンスにチャンネルのリソースは無いので、チャンネルの操作もスペースの ARN で判定します。`roleArn` を渡すスペースの作成と更新には `iam:PassRole` が、タグ付きの作成には `repostspace:TagResource` も必要です。ユーザーとグループの区別はできないので、管理者はすべて `userAdmins` に報告します。メールを送る `SendInvites` は送信も記録もせず HTTP 501 のままです。[範囲と制限](../aws-repostspace.md)

`--repostspace-member 参加者名=アクセサーID` は、参加者用の質問画面を有効にし、対応をチームの SQLite に固定します。参加者本人の認証済み ID を使い、運営者が選択した演習用 ID では利用できません。チャンネルの閲覧にはスペースの管理者登録またはロールと、チャンネルのロールの両方が必要です。投稿にはさらに `ASKER` が必要です。投稿者本人が引き続き閲覧できる間は、その質問を削除できます。各操作は同じトランザクション内で現在の権限を確認します。スペース削除時には外部キーにより質問も削除します。質問画面と Scalar はローカル専用の API を共有します。AWS の利用者サイトや IAM Identity Center への接続は行いません。

### DataSync の S3 転送

AWS DataSync は S3 ロケーション、タスク、タスク実行を 3 つの専用テーブルに保存し、ローカル S3 のバケット間でオブジェクトをコピーする。実行は開始時に `LAUNCHING`（同じタスクに実行中のものがあり TaskQueueing が ENABLED なら `QUEUED`、1 タスク 50 件まで）となり、エンジン時計で 3 秒経過後の最初の DataSync リクエストの中で、一覧、フィルター、コピー、検証を 1 トランザクションで行う。背景のワーカーは持たない。各ロケーションの BucketAccessRoleArn は datasync.amazonaws.com を信頼するローカル IAM ロールでなければならず、そのポリシーで s3:ListBucket、s3:GetObject、s3:PutObject を評価する。`ERROR` で終わる実行と取り消された実行は転送先を変更しない。エージェント、S3 以外のロケーション、スケジュール、CloudWatch Logs、マニフェスト、タスクレポート、削除処理は拒否または HTTP 501 とする。ロケーションの作成と更新では、バケットの存在と、ロールの存在および datasync.amazonaws.com への信頼を確かめ、満たさなければ InvalidRequestException で拒否する。実行では、既定で除外されるパス（.snapshot で終わるパス、/.aws-datasync、/.awssync、/.zfs）を転送しない。Basic モードでは、ガイドが転送できないとするキー（/ で始まる、または //、/./、/../ を含むもの）を FilesSkipped として扱う。ErrorCode は、トラブルシューティングガイドが名前を挙げる状況では FsS3HeadBucketFailed と SrcLocHitAccess を使い、それ以外は Simulator で始まる独自の値で、AWS のコードではない。有限モデル `formal/DataSyncExecutions.tla` は実装の証明ではない。詳細は [AWS DataSync](../aws-datasync.md) に記す。

### B2B Data Interchange のトランスフォーマージョブ

AWS B2B Data Interchange の `StartTransformerJob` は、同じリージョンの S3 にある X12 850 004010 の発注書 1 件（64 KiB 以下）を読み、AWS の入門チュートリアルにある purchaseOrder の JSON へ変換して同じリージョンのバケットに書く。ジョブ行と出力オブジェクトは 1 つのトランザクションで保存し、拒否された呼び出しは何も残さない。変換規則は組み込みで、トランスフォーマーに保存された JSONata/XSLT は評価しない。壊れた EDI は failed のジョブとして記録し、出力を書かない。ジョブは 30 日後に参照できなくなる（読み取り時にエンジンの時計で判定する）。[仕様と制限](../aws-b2b-data-interchange.md)

### GuardDuty の検出結果とメンバー

Amazon GuardDuty の検出結果とメンバーアカウントは、検出器の行に外部キーで結び付いた専用テーブルに保存する。GuardDuty にはイベントを受け取る API がない。検出結果は、`CreateSampleFindings` が作るサンプル（`additionalInfo` に `{"sample":true}`、公式の種類別ページで重要度が固定されている 7 種類だけ）か、同じリージョンの CloudTrail のイベント履歴に対するシミュレーター独自のルールの結果のどちらかになる。ルールは、成功した `StopLogging` と `DeleteTrail`、バケットのパブリックアクセスブロックの削除と全設定の無効化だけを対象とし、公式の文書で意味が一致する 2 種類の検出結果を作る。検出結果には、ルール名と元のイベントの写しを残す。評価はバックグラウンドの処理を使わず、GuardDuty の各トランザクションの最初に行う。このため、イベントが起きた時点で保存されていた抑制ルールが適用される。イベント ID を主キーとし、1 つのイベントから作る検出結果を 1 件に限る。アクションが ARCHIVE のフィルターは作成時点の新しい検出結果だけをアーカイブし、評価できない条件は保存時に拒否する。旧版で保存された評価できないフィルターは読めるまま残し、生成時に名前を示して拒否する。検出結果は作成から 90 日を読み取り時にエンジンの時計で判定し、アーカイブなどの一括変更はすべて成功するか何も変えない。メンバーは招待を送らない Created の状態で保存し、管理者自身は未処理として返す。[仕様と制限](../aws-guardduty.md)

Amazon Bedrock AgentCore の Runtime コントロールプレーンは、エージェントランタイム、その不変なバージョン、ランタイムエンドポイント、クライアントトークンをチームごとの SQLite の専用テーブルにリージョン別に保存する。作成でバージョン 1、それを指す DEFAULT エンドポイント、ランタイム ID を名前とするワークロード ID を作り、更新ごとに次のバージョンを保存して DEFAULT を最新へ移す。ほかのエンドポイントは明示的に移すまで指定バージョンに留まる。CREATING と UPDATING は 2 秒後に READY、コードを配置できなかったときは CREATE_FAILED か UPDATE_FAILED となり、エンジン時刻で読み出し時に評価する。削除はすべてのバージョン、エンドポイント、ワークロード ID を取り除く。各操作はサービス認可リファレンスの依存アクション（iam:PassRole、DEFAULT エンドポイントの作成、削除時のエンドポイントとワークロード ID の削除、タグ付き作成の TagResource）を状態の変更前に評価する。データプレーンの InvokeAgentRuntime は、codeConfiguration の Python ZIP を持つバージョンを、Lambda と同じ隔離された CPython/WASI で 1 要求ごとに新しく起動して実行する。ZIP は作成・更新時に実行ロールの権限で S3 から読み、バージョンと一緒に保存する。読めなくても要求は従来どおり受け付け、そのバージョンと DEFAULT エンドポイントを失敗の状態にして理由を failureReason に示す。DEFAULT は直前の正常なバージョンで応答を続け、失敗したバージョンのコードは読み直さない。ゲストにソケットはないため、HTTP サーバーの代わりに `bedrock_agentcore` の必要な名前だけを持つ小さなモジュールを供給し、`app.run()` が保持中の 1 要求に答える。エージェントは実行ロールとして既存の制限付き SDK ブリッジだけを使う。セッションはバージョンと期限だけを持つ行で、メモリは引き継がず、ペイロード・応答・出力は保存も記録もしない。StopRuntimeSession は行を消し、実行中の要求を止める。コンテナイメージ、VPC、MCP/A2A、JWT 認可、ストリーミングは理由を示して拒否する。[仕様](../aws-bedrock-agentcore.md)

[Amazon Nova Act](../aws-nova-act.md) は、ワークフロー定義、ワークフロー実行、セッション、アクトをチームごとの SQLite に保存する（`internal/aws/catalog/nova_act.go`）。状態を進めるのはクライアントで、終わりの状態は変わらない。実行は 1 週間、アクトは 24 時間を過ぎると、読み取り時に `TIMED_OUT` になる。モデルもブラウザも動かさないため、次の操作をモデルに尋ねる `InvokeActStep` は 501 で断り、アクトの指示文は検査だけして保存しない。

### Optional console artifact

The optional browser embedding build reuses the same console source but writes a separate ES module, stylesheet and legal inventory. It runs in a dedicated browsing context with an injected authenticated request function. It does not change standalone routing or authentication and does not register a cross-origin route or proxy in the Simulator binary. Capability projection is a host presentation concern, not authorization; the backend must check every operation independently.

### 配布時の接続設定

`entra-saml --wait-for-sp` はメタデータを先に発行する。専用の非公開ディレクトリで明示した SP の証明書と応答先を一度だけ受け付ける。登録が終わるまでサインインを拒否する。

[エミュレーターのユーザープールへの SAML サインイン](../aws-service-routing.md#saml-sign-in-for-emulator-pools) は `cognito.federation` を Tenka に割り当てた場合だけ有効にする。Tenka は SAML の要求と応答の検証、属性の対応付け、サインアップと認証のトリガー呼び出しを受け持つ。ユーザー、認可コード、トークンはエミュレーターが持つ。エミュレーターは MFA を必須にしたプールで認可コードを発行しないため、Tenka は発行の間だけ MFA を任意に変更し、終わると必須に戻す。その間、Tenka を通るプールへの要求は、コンテナのビルドの中からの要求も含めて待つ。エミュレーターへ直接行く要求は待たないので、その間は、第 2 要素を有効にしていない利用者がパスワードだけでサインインできる。変更前にプールへ印を付けるので、途中で停止しても次の起動で元に戻せる。

[ロールのポリシーの条件](../aws-service-routing.md#conditions-of-a-roles-policies) は `iam.policy-conditions` を Tenka に割り当てた場合だけ評価する。既定のポリシーは割り当てている。エミュレーターは、CloudFormation がロールの名前で送る要求の多くで、条件に使う値を評価に渡さない。Tenka はスタックの変更前に、テンプレート、パラメーター、タグから値を作り、条件が成り立つ操作だけを条件なしで許可した使い捨てのロールを作る。元のロールには権限を足さないので、同じロールを使うほかの処理の権限は変わらない。使い捨てのロールは運営者だけが引き受けられ、スタックの変更が終わると消える。ロールが直接送る要求は、先にエミュレーターへ渡す。アイデンティティベースのポリシーに許可がないという理由で断られたときだけ、断られた操作とリソースについて条件を評価し、成り立てばその1つの許可だけを持つ使い捨てのロールで送り直す。評価に使う値は、呼び出し元、リージョン、時刻、要求とリソースのタグ、`PutMetricData` の名前空間である。Lambda 関数の要求はエミュレーターの中だけを通る。Tenka の Node.js レイヤーを持つ関数は、断られた要求と応答を Tenka に渡し、同じ評価を受ける。関数が渡した応答は証拠にならないので、リソースを1つに特定しない拒否では、特定のリソースへの `Deny` がある操作を許可しない。Python の関数は対象にならない。

[委譲したサービスの一覧](../aws-service-routing.md#see-delegated-resources-in-the-console) は、エミュレーターが持つリソースを Tenka のコンソールに読み取り専用で表示する。エミュレーターはこの照会に自身の運営者の権限で応答する。そのため、演習用の ID を選んでいない運営者のセッションにだけ一覧を返す。ブラウザーには名前と主な属性だけを渡し、エミュレーターの接続先、認証情報、エラーの本文は渡さない。CodeBuild のプロジェクトだけを委譲した場合は、Tenka が実行するビルドのフェーズとログも表示する。エミュレーターが CloudWatch Logs を担当する場合、ログは運営者専用の `GET /_simulator/v1/emulator-resources/log-events` で、指定したストリームの最後の 1,000 件だけを読む。スタックのイベント、リソース、出力も、同じ場所の `stack-events`、`stack-resources`、`stack-outputs` で、スタックの ID を指定して読む。イベントには状態の理由を含めるが、リソースのプロパティは渡さない。Tenka が受け持つ部分が終わるまで、スタック自身の `CREATE_COMPLETE` は出さない。

[エミュレーターだけを知る起動スクリプト](../aws-service-routing.md#a-start-script-that-knows-only-the-emulator)から起動した場合に限り、Tenka は次の3つも行う。スタックの操作とコンテナービルドの[進捗](../aws-service-routing.md#see-the-progress)を標準出力に出す。エミュレーターのコンテナーのメモリの上限が 4 GiB より低いと、エンジンのメモリの半分までの範囲で上げ、そのことを表示する。変えるのは、エミュレーターのポートを公開しているコンテナーだけである。上限はコンテナーを作り直すまで残る。公開中のページと、それを開くコマンドも表示する。

ブラウザー用の接続先を有効にすると、SDK のディレクトリに `open-browser` を置く。運営者が実行したときだけ、使い捨てのプロファイルで Chrome を開く。ローカルの Entra のサインイン画面は、コードのファイルを表示するコマンドを示し、コードは示さない。

[ブラウザー用の接続先](../aws-service-routing.md#isolated-browser-endpoints) は使い捨てのローカル環境で明示的に有効にする。エミュレーターが管理するリソース名に限ってループバックに対応付ける。システムの DNS と信頼ストアを変更しない。API Gateway の REST API と HTTP API は、両方の一覧で ID が一意で、既定のエンドポイントが有効な場合だけ登録する。

ブラウザー経由の認可コード交換では登録済みの配信元とリダイレクト先のオリジンを照合する。コードと PKCE の検証は接続先の Cognito が担当する。転送処理は正常な交換で受け取ったトークンのダイジェストに配信元、ディストリビューション、ドメイン、ユーザープールと期限を結び付ける。API Gateway への認証付きの GET、DELETE と、JSON か本文なしの POST、PUT、PATCH は、この照合を通った場合だけ転送する。トークンの検証とテナントごとのアクセス判定は引き続き転送先の責務とする。

Amazon Location Service のジオフェンス、デバイス位置、トラッカーとコレクションの関連付けは、コレクションまたはトラッカーの行に外部キーで結び付いた専用テーブルに保存し、親の削除と同時に消える。ポリゴンと円は公式ドキュメントの規則（閉じたリング、外周は反時計回りで内側は時計回り、交差や接触の禁止、頂点 1,000 以下、半径 100 km 以下）で検証し、包含判定は経度緯度平面と球面距離によるシミュレーター独自の規則と明記する。位置の受信から 30 日の保持、デバイスが最後にいたジオフェンスの 30 日保持、TimeBased・DistanceBased・AccuracyBased の位置フィルタリングは、バックグラウンド処理を持たず読み取り時にエンジンの時計で判定する。ENTER と EXIT のイベントは、シミュレーターの EventBridge がデフォルトのイベントバスを扱わないため配信せず、公式のイベント形式でリージョンごとに最新 1,000 件を保持し、チーム運用者だけが一覧できる。場所の検索は、運用者が AWS の API ではない制御 POST /_simulator/v1/location/places で渡した場所だけを、チーム共通の 1 組として返す。Esri、HERE、Grab のデータは持たないので、DataSource、補助カテゴリ、PlaceId で出所を SimulatorOperatorData と示す。場所が渡されていなければ、空の結果ではなく ValidationException で「検索していない」と答える。文字の一致と順位はシミュレーター独自の規則とする。地図と経路は地図データがないため 501 を返す。[仕様と制限](../aws-location.md)

Amazon Forecast のデータセットインポートジョブは、ジョブをデータセットの子としてカタログ行に保存し、リクエストのトランザクションの中でローカル S3 の CSV オブジェクトを 1 つ読み込む。読み込みは、呼び出し元の iam:PassRole を確認したうえで、forecast.amazonaws.com を信頼し s3:GetObject を許可するローカル IAM ロールとして行う。各行をスキーマの属性順に検証し、成功すれば ACTIVE とフィールド統計を記録し、データやロールの問題は CREATE_FAILED とメッセージだけを残してデータセットを変えない。データセットグループは同じドメインの各タイプ 1 つずつ最大 3 データセットを持つ。サービスのアルゴリズムは持たず、模倣もしない。予測子と予測は、シミュレーターが定義して専用の AlgorithmArn で名乗る 1 つの基準手法だけで計算し、ほかの AlgorithmArn、AutoML、HPO は拒否する。基準手法は、保存したターゲット時系列のオブジェクトを項目と予測期間ごとに合計し、季節内の同じ位置にある過去の値の平均と経験分位点を予測値にする。学習と予測はリクエストのトランザクションの中で終わるので、保存した予測子と予測は必ず ACTIVE であり、計算できない要求は何も保存せずに拒否する。QueryForecast は別サービス forecastquery として同じ保存値を返す。公開モデルの Arn パターンは IAM ロール ARN に一致しないため、ロールとフィルター値だけパターンを置き換える。[仕様と制限](../aws-forecast.md)

Amazon Kendra は、インデックスとデータソースの設定に加え、BatchPutDocument で追加したインライン PLAIN_TEXT 文書をチームごとの SQLite の専用テーブルにインデックス単位で保存する。文書の追加・置換・削除は同期的に行い、インデックスを削除すると文書も削除される。Query と Retrieve は保存済み文書を小文字化した英数字の語による BM25 で順位付けし、Query は最大 100 語の抜粋と強調表示、Retrieve は最大 200 語のパッセージを返す。Kendra の意味的な順位付け、回答抽出、FAQ、属性フィルター、アクセス制御リスト、S3 からの取り込み、データソースの同期は行わず、該当する入力は ValidationException、未実装の操作は HTTP 501 とする。各操作はインデックス ARN への kendra の操作を状態を読む前に評価し、RoleArn を伴う作成・更新は iam:PassRole も評価する。AccessDeniedException を含む各エラーは API リファレンスどおり HTTP 400 で返す。AWS は 2026-06-30 に Kendra をメンテナンスモードとし、2026-07-30 に新規顧客の受付を終了しているため、既存顧客向けの API として扱う。[仕様](../aws-kendra.md)

### AWS IoT Wireless のテストアップリンク

AWS IoT Wireless の宛先、LoRaWAN のデバイスプロファイルとサービスプロファイル、ワイヤレスゲートウェイ、ワイヤレスデバイスは、チームごとの SQLite にリージョン単位で保存する。`TestWirelessDevice` は公式に定義された `Hello` ペイロードをデバイスが指定する宛先まで届け、デバイスごとに最後の 1 件だけを外部キー付きのテーブルに記録する。統計 API と一覧はその時刻を返す。宛先のロールの権限を評価したうえで、宛先が指す AWS IoT ルールの待ち行列か MQTT トピックへ、記録と同じトランザクションで渡す。届かなかった場合は、応答の文に理由を書く。無線と LoRaWAN ネットワークサーバーはないため、電波強度や周波数などの測定値は作らず、メッセージに含めない。ダウンリンク、FUOTA、マルチキャスト、位置情報、Sidewalk は 501 または検証エラーで拒否する。[保存と認可の仕様](../aws-iot-wireless.md)

### AWS IoT Greengrass V2 のコンポーネントとデプロイ

AWS IoT Greengrass V2 のコンポーネントバージョン、デプロイ、接続情報は専用の SQLite テーブルに保存する。レシピは JSON または YAML の 1 文書として検証し、送られた形式のまま保持し、もう一方の形式も書き込み時に作成する。デプロイは同じリージョンの AWS IoT のモノまたはモノのグループと保存済みのプライベートバージョンだけを参照し、同じターゲットへの新しいデプロイは以前の ACTIVE なリビジョンを CANCELED にする。キャンセルと削除、リビジョン番号の採番は 1 つの書き込みトランザクション内で行う。コアデバイスは、運営者だけが使える `POST /_simulator/v1/greengrass/core-devices` で報告した合成の状態とコンポーネントを、既存の AWS IoT のモノに対して保存する。Greengrass nucleus は動作しないため、コアデバイスへのデプロイは `QUEUED` のまま届かず、報告した状態も変えない。V1 API は 2026 年 10 月 7 日のサポート終了に合わせて提供しない。[範囲と API の流れ](../aws-iot-greengrass.md)

### GameLift Streams のストリームグループ

Amazon GameLift Streams のアプリケーションとストリームグループは、カタログ行として保存する。アプリケーションの作成時には、同じトランザクションでローカル S3 を確認する。同じリージョンのバケットに実行ファイルがあれば READY、なければ ERROR（StatusReason は accessDenied）にする。内容のコピー、キャッシュ、レプリケーションは行わない。ストリームグループは、プライマリロケーション（リクエストのリージョン）と指定したロケーションを持ち、キャパシティはストリームクラスのテナンシーの倍数に制限する。アプリケーションとの関連付けはグループとアプリケーションの両方の行に、1 つのトランザクションで記録する。デフォルトアプリケーションは常に関連付けられたアプリケーションの中から選ぶ。関連付けのあるアプリケーションは削除できない。作成から 180 日以降の新しい関連付けと 365 日後の失効は、読み取り時にエンジンの時計で判定する。コンピュートは確保しない。そのためストリームセッションは、キャパシティが見つからない場合の公式の結果である ERROR（StatusReason は placementTimeout）として、ストリームグループの子の行に記録し、ACTIVE や CONNECTED にはしない。SignalRequest は保存しない。セッションへの接続とファイルのエクスポートは、WebRTC のシグナリングと動作中のアプリケーションを必要とするため実装せず、501 を返す。[仕様と制限](../aws-gameliftstreams.md)

### FSx のファイルシステムとボリュームとバックアップ

Amazon FSx のファイルシステム、ボリューム、バックアップは、カタログ行として保存する。OpenZFS のファイルシステムは、ルートボリュームと同じトランザクションで作る。ボリュームはファイルシステムを親に持ち、親ボリュームの ID からファイルシステムを特定する（`Op.Through`）。パスは親ボリュームから導出し、名前の変更は配下のパスにも同じトランザクションで反映する。OpenZFS のファイルは、ボリュームごとの木として同じ SQLite に置く。木は最大 128 KiB のブロックを参照し、スナップショット、クローン、バックアップは参照だけを写すので、共有するブロックは 1 回だけ数える。最後の参照が消えたブロックと使用量は、トリガーが同じトランザクションで片付ける。データは全体で 64 MiB、ファイルとブロックは 50,000 件までとし、増やす操作だけを上限で断る。ボリュームは[ローカルポート](../local-ports.md)で NFSv3 クライアントに応答する。サーバーの処理は Storage Gateway のファイル共有と同じもので、保存先だけが違う（`nfsStore`）。接続の限り方も同じで、ルートボリュームのパスに 128 ビットの乱数を加える（AWS では `/fsx`）。NfsExports は操作のたびに読み直し、実現できないオプションは作成と更新のときに断る。ファイルシステムとボリュームは、ポートが開いている間だけ AVAILABLE とする。開かないときは CREATING と PENDING のままにし、理由をボリュームの LifecycleTransitionReason で返す。SMB、iSCSI、Lustre のプロトコルは提供しないため、Lustre のファイルシステムは CREATING のままにする。UpdateFileSystem は Lustre の保守時刻と圧縮方式、永続型のバックアップ時刻と保持日数を更新する。設定の保存に限り、自動実行やファイル圧縮はしない。OpenZFS では、バックアップの設定や時刻は、その場で変更する。容量、IOPS、スループット、ネットワークの種類は、変更するディスクやネットワークインターフェイスがないため、PENDING の管理アクションとして記録し、現在の値は変えない。バックアップは、ファイルシステムと全ボリュームの設定に加えて、OpenZFS ではボリュームのファイルを持ち、応答の時点で AVAILABLE とする。スナップショットは含めない。CreateFileSystemFromBackup は、バックアップから、ファイルシステムと新しい ID のボリュームとファイルを、新しいパスで 1 つのトランザクションに作る。削除時の最終バックアップも、削除と同じトランザクションで保存する。作成中のファイルシステムに対する AWS の応答は公開文書に記載がなく、これらの状態はシミュレーターの判断である。Windows はドメインコントローラーを持つディレクトリを、ONTAP はストレージ仮想マシンを必要とし、どちらもないため拒否する。コンソールは Lustre の設定の差分を UpdateFileSystem に渡し、対象 ID を指定した DescribeFileSystems で保存結果を照合する。自動バックアップの設定は永続型でのみ表示する。詳細は [Amazon FSx](../aws-fsx.md) を参照する。

### MediaConnect のフローとソースと出力

AWS Elemental MediaConnect のフロー、ソース、出力は、AWS カタログの共有テーブルの行として保存する。ソースと出力はフローの ID を親に持ち、DeleteFlow はフローと子をひとつのトランザクションで削除する。フローは STANDBY で作られる。メディアを運ぶ実装はないため、保存する状態は STANDBY と ERROR だけで、ACTIVE にはしない。StartFlow は、公式の例のとおり開始時点の状態 STARTING を応答し、フローを ERROR にする。DescribeFlow は ERROR のフローの Messages.Errors に理由を返す。StopFlow は STOPPING を応答して STANDBY に戻す。DeleteFlow は、公式の説明のとおり STANDBY のフローだけを削除する。受信アドレス、送信アドレス、リスナーアドレス、接続相手のアドレスは割り当てず、ソースの健全性を示すメトリクスやイベントも出さない。暗号化、エンタイトルメント、メディアストリーム、VPC インターフェイス、NDI、ルーター連携の値は BadRequestException で拒否する。認可はサービス認可リファレンスの依存アクション（CreateFlow の AddFlowSources、AddFlowOutputs、TagResource、DeleteFlow の RemoveFlowSource、RemoveFlowOutput）を含めて書き込みの前に評価する。

AWS を有効にしたネイティブ Rust 版では、`CreateGateway`、`DescribeGateway`、`ListGateways` で MediaConnect ゲートウェイの設定を保存・取得・一覧表示できます。送信先とネットワークの範囲は IPv4 CIDR 形式で指定します。保存済みの `ACTIVE` は設定上の状態です。実機の登録、ブリッジの接続、メディアの送受信は行いません。

### MediaConvert の音声ジョブ

AWS Elemental MediaConvert のジョブは、AWS カタログの共有テーブルの行として保存する。終わっていないジョブは `aws_mediaconvert_work` にも行を持つ。この行は、作成時に検査した設定から作った計画（入力、出力の場所、形式、ロール）を持つので、後からプリセットやテンプレートを変えてもジョブは変わらない。常駐ループは、PAUSED でないキューのジョブを優先度と投入順で 1 件ずつ実行する。入力の読み取り、変換、出力の書き込みを分け、変換中はトランザクションを持たない。出力オブジェクト、ジョブの終了、作業行の削除はひとつのトランザクションで確定する。そのため、停止で中断したジョブは何も書かずに再起動後にやり直し（3 回まで）、実行中に取り消したジョブも何も書かない。S3 の読み書きはジョブの Role の権限だけで行い、実行のたびに判定する。変換は Go の標準ライブラリだけで行う PCM WAV から WAV への変換に限る。ビット深度の削減とモノラル化は 1 回だけ最近接の偶数に丸め、ディザは加えない。それ以外のコーデック、コンテナ、設定は CreateJob が名前を挙げて拒否し、入力に原因がある失敗は公式の ErrorCode を付けて ERROR で終える。詳細は [AWS Elemental MediaConvert](../aws-mediaconvert.md) を参照。

### HealthImaging の DICOM インポート

AWS HealthImaging は、データストアとイメージセットを汎用カタログの行に、インポートジョブを `aws_mi_jobs`、イメージセットの各バージョンのメタデータを `aws_mi_versions` に保存する。`StartDICOMImportJob` はデータストアに対する認可と `dataAccessRoleArn` への `iam:PassRole` を評価し、ACTIVE のデータストアでのみリクエストの中でジョブを最後まで実行する。ロールは medical-imaging.amazonaws.com を信頼するローカル IAM ロールでなければならず、そのポリシーで s3:ListBucket、s3:GetObject、s3:PutObject を評価する。ジョブはローカル S3 の DICOM P10 ファイル（暗黙的または明示的 VR リトルエンディアン、最大 200 件）を有界なパーサーで読み、決まった要素だけをメタデータに残し、結果ファイルとともに 1 つのセーブポイントでコミットする。失敗したジョブはイメージセットも結果ファイルも残さない。ピクセルデータは読まず保存もしないため、ImageFrames は返さず、`GetImageFrame` と `CopyImageSet` は HTTP 501 とする。更新は最新バージョン ID を要求し、非プライマリのイメージセットの保護属性は force がある場合のみ変更する。有限モデル `formal/HealthImagingImports.tla` は実装の証明ではない。詳細は [AWS HealthImaging](../aws-healthimaging.md) に記す。


### HealthLake の FHIR リソースとジョブ

AWS HealthLake のデータストア、インポートジョブ、エクスポートジョブは汎用カタログの行に、FHIR リソースの現在のバージョンは `aws_healthlake_resources` に保存する。データストアを削除すると、そのリソースとジョブも同じトランザクションで消える。データストアは作成から 1 秒後に ACTIVE と読め、`DatastoreEndpoint` は要求を受けたループバックのアドレスにある公式のパス `/datastore/{データストア ID}/r4/` を返す。このパスは署名スコープ healthlake で選び、データストアの ARN に対する `healthlake:CreateResource`、`ReadResource`、`UpdateResource`、`DeleteResource`、`SearchWithGet`、`SearchWithPost` を、データストアを読む前に評価する。扱うのは Patient、Encounter、Observation、Condition の作成、読み取り、更新、削除、検索だけで、要素名、JSON の型、必須要素、code 要素の値を R4 の定義の表と照合する。プロファイル、不変条件、用語集は検証しないため、完全な FHIR 検証とは主張しない。表にない要素、検索パラメーター、修飾子、ヘッダーは無視せず拒否する。トークンを検証しないため、SMART on FHIR のデータストアへの FHIR 要求は HTTP 501 とする。`StartFHIRImportJob` と `StartFHIRExportJob` は `iam:PassRole` を評価し、healthlake.amazonaws.com を信頼するローカルの IAM ロールの権限で、ローカル S3 の NDJSON をリクエストの中で読み書きする。ジョブの結果はジョブの行と同じトランザクションに入り、FAILED のジョブはリソースも結果ファイルも残さない。合成データ専用である。詳細は [AWS HealthLake](../aws-healthlake.md) に記す。

### さくらのクラウドの IaaS 構成

[リージョン、ゾーン、プランの参照](../sakura.md#regions-zones-and-plans)は、起動時のゾーンと所有者を確認した後、IaaS の共通検索で 2 リージョン、6 ゾーン、ディスクとサーバーの構成を返す。一覧と詳細は同じ読み取り専用のデータを使い、他のゾーンを参照しても操作先は変わらない。プランは作成 API が受け付ける構成に限定し、実機の空き状況や接続先は返さない。

さくらのクラウドは、明示的に有効にしたときだけ、設定した所有者を確認し、IaaS API 1.1 のサーバー、ディスク、スイッチ、NIC、パケットフィルタ、ブリッジ、ノート、アイコン、公開鍵の構成を SQLite に保存する。資源の間の接続は外部キーで守り、使用中の資源の削除を断る。VM、通信、ディスクの中身はなく、電源や監視の操作は断る。検索は行を読むところだけをトランザクションに入れ、1 回の語、値、キー、アスタリスクを合計 100 個までとする。アイコンは受け付けたときに一度だけ復号する。[さくらの仕様](../sakura.md)

所有者が「ネットワーク」を開くと、スイッチ、ブリッジ、NIC、パケットフィルタを操作できる。画面と API リファレンスは起動時に指定した同じゾーンの IaaS API を使う。リファレンスは、各資源の一覧、作成、詳細、更新、削除と、接続・切断の計 27 操作を扱う。接続先の組み合わせと上限は API の資源定義から取得する。NIC の作成には既存のサーバー ID を指定する。ルールの更新時は、取得時のハッシュを渡し、競合したときは再取得を促す。保存後に読み込みが失敗しても、画面の更新で書き込みは繰り返さない。

### さくらのオブジェクトストレージと AppRun

IaaS の構成と同じ `--enable-sakura-disks` で、オブジェクトストレージの管理 API と S3 互換のデータ API、AppRun（共用型）の管理 API も有効になる。AWS の S3 とはコードも状態も共有しない。バケットは管理 API だけで作り、データ API の CreateBucket は 501 で断る。サイトアカウント、パーミッション、アクセスキー、オブジェクトは、所有者として設定した 1 人のものとしてチームの SQLite に保存する。データ API は、ホストのトークンと所有者を先に確かめ、そのうえで署名バージョン 4 とキーごとの権限を評価する。期限付き URL と `public-read` でも、ホストのトークンは省けない。アクセスキーは乱数のダミー値を発行し、秘密は応答で一度だけ返す。署名の検証に秘密そのものが要るので、非公開の SQLite に保存する。データの量と件数には上限を置き、上限を超える書き込みはすぐに断る。保存済みオブジェクトの ACL の変更には、読み書き両方の権限かサイトアカウントのキーを求める（シミュレーターの選択）。同時に扱うオブジェクトのバイト数にも上限を置き、超える要求は 503 で断る。

オブジェクトストレージの画面はローカルで認証した所有者だけに表示する。IaaS のゾーンとは別に石狩と東京のサイトを選び、管理 API からサイトアカウント、バケット、パーミッションを操作する。使用量は同じバケットのオブジェクトとアップロード済みのパートから取得する。画面はデータ API を呼ばず、アクセスキーも取得しない。アカウントやパーミッションの削除時には関連キーへの影響を示す。

AppRun（共用型）の画面は設定された所有者が使う。利用登録、作成、一覧、詳細、数値設定の変更、削除にはゾーンの指定が不要な管理 API を使い、バージョンとトラフィック配分を読み取る。画面から送る変更は編集した数値だけとし、環境変数やコンポーネントを置き換えない。削除には名前の一致を求める。操作結果を確認できないときは再送せず、再読み込みを求める。

AppRun は設定の保存だけで、コンテナを動かさず、イメージも取得しない。状態は常に `UnHealthy`、`public_url` は常に空とする。レジストリのパスワードと secret の値は、形を確かめたあと保存しない。どちらも新しい待ち受けポートを開かず、外へ通信しない。[オブジェクトストレージの仕様](../sakura-object-storage.md)、[AppRun の仕様](../sakura-apprun.md)

### Red Hat OpenShift Service on AWS

`--rosa-owner` を指定した場合に限り、OpenShift Cluster Manager のクラスター設定 API を `/_simulator/providers/rosa` で提供する。チームの SQLite に所有者を固定し、認証済みの演習 ID が一致する場合にだけ操作を許可する。公式 Go SDK、管理画面、Scalar が同じ API を使う。名前の一意性、件数の上限、ワーカー数の検査と書き込みは同じトランザクションで扱う。

保存するのは希望する構成だけで、クラスターの状態は `pending` にとどまる。インストーラーのロール ARN は架空のアカウントの設定値であり、権限を与えない。AWS への接続、OpenShift の起動、ワークロードの実行は行わない。[操作と制限](../rosa.md)

### VMware Cloud on AWS

`--vmware-cloud-owner` で所有者を指定したときだけ、独立したプロバイダー `vmware-cloud` が VMware 自身の API を提供する。組織、接続済みの AWS アカウント、互換サブネット、SDDC、クラスター、ホスト、タスクを構成として SQLite に保存する。ESXi、vCenter Server、NSX は動かさない。そのため SDDC は常に `FAILED` とし、作成のタスクも理由付きの `FAILED` で終える。vCenter の URL は返さない。名前の変更や削除のように構成だけで済む操作は `FINISHED` とする。互換サブネットは、同じトランザクションの中で EC2 の既存サブネットを読む関数 1 つから得る。AWS の権限や状態は引き継がない。

公式クライアントは最初に API トークンをアクセストークンへ交換する。交換を担うのは、ローカルのトークンを知っているアクセス境界である。受け取るのはこのシミュレーターのアクセストークンだけで、返すトークンはこのプロバイダーのパスだけを開き、元のトークンの期限と 30 分の早いほうで切れる。元のトークンが失効すれば使えない。要求の検査、コンソールの画面、API リファレンスは、1 つのフィールド定義から作る。[仕様と制限](../vmware-cloud-on-aws.md)

### Native AWS-managed IAM policy catalog

Native IAM owns an explicit catalog of immutable AWS-managed policy pins.
The AWS ARN, stable local identity and pinned document are separate from
customer-managed policy state. Role attachment, version retrieval, pagination
and native CloudFormation role creation use the same catalog. Unknown AWS ARNs
are not accepted on trust. Existing attachment and role-incarnation checks apply
to both namespaces. Native CloudFormation's limit of one pinned attachment is
unchanged. A service role with a catalog attachment uses native IAM even
when it also declares inline policies. The stack checks both write permissions
and records the role generation in the same transaction. With delegated IAM,
native creation, replay and deletion of these attachments fail before writing.
Delegated CloudFormation retains its own resource operations. The policy
does not install a runtime layer or execute the Lambda Insights extension.

### Rust 版の AWS カタログ: 5 サービスの保存メタデータ

Rust 版の AWS カタログでは次のメタデータを SQLite で扱う。

- Amazon Location は場所インデックス、経路計算設定、トラッカー、ジオフェンスコレクションを作成・更新する。DescribeGeofenceCollection は対象の保存行と件数を同じトランザクションで読む。トラッカーとコレクションで KMS や EventBridge の指定を含む書き込みは HTTP 501 を返す。追跡、場所検索、経路計算は行わない。
- DataZone は既存ドメインのプロジェクトを作成・更新し、アセットタイプ、アセット、購読要求の参照が残る間は削除を拒否する。
- MediaLive のチャネル詳細と一覧、Image Builder のレシピ・パイプライン・インフラストラクチャ設定の一覧、CodeGuru Reviewer のリポジトリ関連付け一覧は保存済みの行から返す。配信、ビルド、コードレビューを開始しない。
- Location はローカルのコレクションに合成した円の定義を保存する。単体登録・一括登録・取得・一覧・一括削除に対応し、Polygon と MultiPolygon の登録には 501 を返す。Geobuf は入力エラーとする。端末の位置判定は行わない。
- Device Farm はローカルプロジェクト内のデバイスプール定義の作成・取得・一覧・更新・削除に対応する。端末は割り当てない。
- Rust 版の AWS Application Migration Service（MGN）では、リージョンごとにアプリケーションとウェーブを各50件まで作成し、両者の関連付けと解除ができます。ソースサーバーが参照するアプリケーションと、アプリケーションが所属するウェーブは削除できません。これらの操作はデータの取り込みや移行を開始しません。
- AppConfig は保存済みの時刻から環境の状態を算出して詳細と一覧に表示する。進行中の記録が参照する環境とデプロイ戦略の削除を拒否する。デプロイは開始しない。
- AppConfig は `LocationUri=hosted` で型が未指定または `AWS.Freeform` の設定プロファイルを作成し、名前・説明の更新と削除に対応する。同じアプリケーションで使用中なら削除に 409 を返す。保存済みバージョンが残る場合は 501 を返して保持する。外部参照・バリデーター・鍵・ロールの設定には対応しない。
- Ground Station は保存済みの追跡設定とミッションプロファイルのタグを扱う。
- AppFabric はカスタマー管理キーを指定しないアプリバンドルをリージョンに 1 件作成できる。子レコードが存在する場合は削除を拒否する。アプリ接続や監査記録の取得・配信は行わない。
- Connect Health は合成ドメインの取得とタグ編集、保存済み購読設定の取得と一覧に対応する。
- GameLift は TERMINAL の別名、宛先のないキュー、JSON 形式のマッチメイキングルールを保存する。ルール評価、フリート作成、配置、通知、ゲームセッション開始は行わない。
- GameLift Streams はログ設定のない保存済みアプリの説明更新とアプリ・グループのタグ操作に対応する。保存済みストリームグループの詳細と一覧では、有効期限に達したグループを EXPIRED と表示し、保存内容は変更しない。Device Farm はプロジェクトのタグ操作に対応する。MediaTailor は保存済みリソースへのタグ追加に対応し、予約された `aws:` 接頭辞を大文字・小文字にかかわらず拒否する。
- MediaTailor は保存済み再生設定に取得・消費の時間帯を単発の予定として保存する。取得は実行しない。予定が残る親の削除は HTTP 409 で拒否する。再生セッションから参照される設定の削除は未対応のため HTTP 501 を返す。
- DataZone は保存済みドメインの名前と説明だけを更新できる。
- ACM の `GetAccountConfiguration` と `PutAccountConfiguration` はリージョンごとに証明書の期限通知設定を読み書きする。通知は送信しない。
- Entity Resolution ではスキーママッピングを作成・更新・削除できる。Lex では保存済み DRAFT ボットのロケールを作成・参照・一覧・更新できる。照合ジョブやボットのビルドは実行しない。
- FSx はスナップショットの名前変更とバックアップ・ファイルキャッシュのローカルレコード削除に対応する。Storage Gateway は空のカスタムテーププールを削除できる。
- CloudSearch はドメイン定義を作成・参照・削除できる。Discovery はインポート済みレコードの削除、Scheduler は保存済みスケジュールの削除、Kinesis Data Analytics は保存済み Flink ランタイム設定の版管理に対応する。ジョブは起動しない。
- Savings Plans は既存のローカルプランの状態を変えずにタグを追加・一覧・削除できる。

上の Go 版の各サービスの説明と区別する。Rust 版は以下の 5 サービスでカタログの 32 操作を新たに登録し、ローカルの設定・記録を既存の検証、保存、読み出しの経路で扱う。サービス全体の互換性や実行系の対応を意味しない。

- **Macie:** 許可リストと検出結果フィルターの設定をカタログ記録で扱う。合成データの許可リストの保存、取得、一覧、削除を比較した。カスタムデータ識別子の作成は未対応で、その後の取得・一覧・削除の一致は未確認。フィルターの各操作と分類ジョブの参照は今回未測定。分類ジョブの実行、S3 オブジェクトの走査、検出結果の処理は今回の範囲外。
- **Resource Explorer:** インデックスとビュー（デフォルトビューの関連付けを含む）の設定、取得、一覧、削除を扱う。対応リソースタイプの一覧は未対応。ストアをまたぐリソースの探索、Search と ListResources は今回未測定。
- **Security Incident Response:** メンバーシップの設定、自己管理ケースの保存、状態の記録、終了と取消を扱う。通知先の追加・変更を伴わない架空の自己管理ケースで比較した。AWS 対応者、通知送信、添付、インシデント対応の自動実行は今回の範囲外。
- **Amazon Connect:** インスタンス、営業時間、キュー、クイックコネクト、エージェント状態の設定、対象を限定した取得、更新、一覧、片付けを扱う。タグ 3 操作は未対応。コンタクトフローとタスクコンタクトの実行、実際の通話、チャット、ルーティングは今回の範囲外。
- **CodeArtifact:** ドメインとリポジトリの設定、説明、一覧、タグ、片付けを扱う。パッケージ実体の公開・取得・処理、パッケージマネージャー用エンドポイント、認証トークン、アップストリーム・外部リポジトリは今回の範囲外。

Go 版との比較は、ループバック上の合成メタデータの通常操作と再起動後の読み出し、片付けに限定した。登録済みでも未測定の操作は互換性確認済みとは扱わない。Rust 版自体の `GET /_simulator/v1/capabilities` が返す登録一覧と区別する。

### Go 版と Rust 版の配布

[配布候補](../releases.md#asset-contract)は同じコミットから作り、既存の Go 版と別名の Rust 版を個別に SHA-256 で照合する。Linux と macOS の amd64、arm64 それぞれで両方の起動に成功してから、従来どおりメンテナーの承認を待つ。呼び出し側は実行ファイルごとに状態の保存先を分ける。
