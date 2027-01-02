# TenkaCloud Simulator

[English](README.md) | 日本語

クラウドのアカウントなしで、APIやコンソールの操作をローカルで練習できる、非公式の学習用シミュレーターです。
AWSを中心に、Google Cloud・Azure・任意で有効化するSakuraの一部にも対応しています。
対応する画面とAPIは、同じSQLiteのデータを操作します。
新規の EC2 管理 VPC には[メインルートテーブルと読み取り専用の IPv4 `local` ルート](docs/ec2-read-discovery.md#native-vpc-lifecycle)が作成されます。明示的な関連付けのないサブネットがどのメインテーブルを利用するかは、VPC コンソールで確認できます。自動移行はありません。既存の EC2 管理 VPC は、停止済みの状態ファイルのコピーに対して[1件ずつ修復](docs/ec2-legacy-native-main-repair.md)できます。CloudFormation の所有権は変更しません。

コンソール、APIリファレンス、SQLite、Python Lambdaの実行環境を1つのGoバイナリに同梱しています。
**ビルド済みバイナリの実行にはGo・Node.js・ホストのPython・Docker・外部DB・実クラウド接続は不要です。
ダミーの資格情報と練習用データだけを使ってください。**

## 起動してサインインする

**Go 1.26.3以降・GNU make・POSIXシェル**を用意し、リポジトリのルートで実行します。

```sh
make start
```

現在のソースをビルドし、`127.0.0.1:4566`で起動します。
`./practice.db`と`./simulator-token`は再利用します。ビルドに失敗した場合、古いバイナリは起動しません。

1. <http://127.0.0.1:4566/_simulator/console/> を開き、日本語表示にする場合は**JA**を選びます。
2. **トークンファイルを選択**で`simulator-token`を選び、**サンドボックスを開く**を押します。
   ファイルはブラウザー内で読み取り、サインイン時にトークンだけを送信します。
   マスクされた入力欄への貼り付けも使えます。
3. **Ctrl+C**で終了します。再び`make start`を実行すると、保存したリソースを引き継ぎます。

operator tokenは、この環境を管理するための資格情報です。参加者には渡さず、Git・ログ・画面録画に残さないでください。
新しいトークンファイルは`0600`で作成します。対話端末では起動時にトークンが表示される場合がありますが、
リダイレクトやCIでは表示しません。**アカウント → サインアウト**で失効するのは、そのブラウザーのセッションだけです。

詳しくは[起動設定・既存バイナリの実行](docs/start.md)、[トークンファイルの形式](docs/login-token-file.md)、
[セッション](docs/console-sessions.md)を参照してください。
このREADMEは、このソースツリーの機能を説明しています。mainと配布済みバイナリでは、Lambda Tailなどの対応が異なる場合があります。
[バイナリのソース・バージョン](docs/releases.md)を確認してください。
[リリース手順](docs/releases.md#asset-contract)では Rust 版を `tenkacloud-simulator-rust_<os>_<arch>` として別に梱包します。利用前にそのファイルの SHA-256 を確認してください。

### オプション：ローカルの Cognito と Entra のサインインを試す

このソースから作ったバイナリで `./dist/tenkacloud-simulator local-sso` を実行すると、
使い捨てのテストユーザーで、内蔵の Entra SAML と Cognito を通るサインインを試せます。
通常のシミュレーターのログインとは別です。[起動と隔離ブラウザーの設定](docs/local-sso.md)。

## まず試す：Python Lambdaを実行してログを見る

上でサインインした管理者として、**AWS**のコンソールを使います。

1. **IAM → ロール → ロールを作成**を開きます。**AWS サービス → Lambda**を選び、
   許可は追加せずに`hello-role`という名前で作成します。
2. **Lambda → 関数を作成**を開きます。名前を`hello-local`にして、
   **許可 → 既存のロール**で`hello-role`を選びます。 **関数を作成**を押します。
3. 次の内容を`lambda_function.py`として保存し、普段使うZIPツールで圧縮します。
   ファイルはZIPの直下に置いてください。関数の実行にホストのPythonは不要です。

```python
def lambda_handler(event, context):
    print("Hello from local Lambda", flush=True)
    return {"message": "hello", "event": event}
```

4. 関数の**コード**タブでZIPをアップロードし、**デプロイ**を押します。
5. **テスト**を開き、`{"name":"world"}`を入力します。**このテストのログ末尾を取得**を選んで
   **テスト**を押すと、レスポンスに入力したイベント、ログに`Hello from local Lambda`が表示されます。

ログ取得は**既定で無効**です。APIでは同期Invokeに`X-Amz-Log-Type: Tail`を指定すると、
`X-Amz-Log-Result`に末尾の最大**4 KiB**をbase64で返します。ログには機密値が含まれる可能性があります。
どの実行の出力も[CloudWatch Logs](docs/cloudwatch-logs.md#lambda-functions)に残ります。標準出力の後に標準エラーを連結するため、時系列順には並びません。
権限は既存の`lambda:InvokeFunction`を使います。

Python 3.12のみ、ゲストメモリ128 MiB、タイムアウト1〜60秒で、任意のネットワーク接続はできません。
この例は権限なしのロールで動きます。S3/SSMを呼ぶ場合はロールへの明示的な許可が必要です。
詳しくは[LambdaのAPI・ZIP制限・関数内SDK](docs/lambda.md)を参照してください。

## サービス別の使い方

対応する操作と制限は各ガイドにまとめています。APIがあっても、画面・CloudFormation・Challengeのすべてに対応するとは限りません。

- **ストレージ・データ：** [S3](docs/s3.md)（[multipart](docs/s3-multipart.md)、日数で削除する[ライフサイクルルール](docs/s3.md#ライフサイクルルール)）、
  [DynamoDB](docs/dynamodb.md)、[Parameter Store](docs/ssm-parameters.md)、
  [Amazon RDS の設定・削除保護・イベント・スナップショット（SQL エンジンは動かない）](docs/aws-rds.md)、
  [仮想マシンを持つスタックで使える PostgreSQL](docs/aws-rds.md#a-database-in-a-cloudformation-stack)。
- **関数・メッセージ：** [Lambda](docs/lambda.md)（API Gatewayを使わずに呼べる[関数URL](docs/lambda.md#関数url)を含む）、[API Gateway](docs/apigateway.md)、
  [SQS](docs/sqs.md)、[SNS](docs/sns.md)、[CloudWatch Logs](docs/cloudwatch-logs.md)（保存期間と、[Lambda関数の出力](docs/cloudwatch-logs.md#lambda-functions)を含む）。
- **認可・シークレット：** [IAM](docs/iam.md)（参加者にロールを作らせる問題で使う[アクセス許可の境界](docs/iam.md#アクセス許可の境界)を含む）、[native SDK / STS](docs/sts-native.md)、
  [Secrets Manager](docs/secrets-manager.md)、[KMS](docs/kms.md)。
  参加者がコードで入るコンソールへのサインインは、[コードを発行したセッションが終わるまで](docs/console-sessions.md)続きます。
- **CloudShell：** [ブラウザーで使うシェル](docs/cloudshell.md)。AWS CLI が、参加者のロールでサインイン済みです。
  仮想マシンの中で動くので、Battle ランタイムが必要です。
- **Amazon ECR** はコンテナイメージを Simulator に保存します。`AWS::ECR::Repository` を作り、
  [作り直した Battle バンドル](test/battle/README.md)で起動した仮想マシンの Docker から `RepositoryUri` を使います。
  [サインイン、送信、一覧表示、取得](docs/design/0001-go-standalone.md#amazon-ecr)にはインスタンスロールの権限が必要です。
  パスワードは発行したリージョンで 12 時間有効です。保存上限は全リポジトリ合計で、状態ファイルを使うと 4 GiB、メモリーだけなら 512 MiB です。
  イメージが残っていてもスタックと一緒に削除するには、`EmptyOnDelete` を `true` にします。
  Rust 版のネイティブ CLI も、同じリポジトリ、イメージ、パスワードを扱い、`AWS::ECR::Repository` を作成できます。
  仮想マシンの中からは、まだレジストリを使えません。`--unsafe-no-auth` で起動すると、`Host` が `RepositoryUri` のレジストリ名である要求に応答します。
- **Session Manager：** コンソールか、`aws ssm start-session` と AWS のプラグインで開く[仮想マシンのターミナル](docs/ssm-terminal.md)。仮想マシンごとに 1 セッションです。
  `StartSession` は、画面が閉じた前のセッションを終わらせて始めます。前の画面が開いている間は `TargetNotConnected` で断ります。
- **ネットワーク：** [EC2/VPC の一覧と VPC の作成・削除](docs/ec2-read-discovery.md)、
  [仮想マシンの公開Webポートへの接続](docs/start.md#the-instance-and-its-public-ports)、
  [選択した VPC のリソースマップ（参照のみ）](docs/ec2-vpc-console.md#read-only-resource-map)、
  [VPC の DNS 設定](docs/ec2-vpc-dns-attributes.md)、
  [VPC への IPv4 ブロックの追加と、VPC・サブネットの IPv6 ブロック（SDK）](docs/ec2-vpc-addresses.md)、
  [マネージドプレフィックスリスト・DHCP オプションセット・サブネットの CIDR 予約の設定の保存（SDK）](docs/ec2-vpc-configuration.md)、
  [Elastic IP アドレスとネットワークインターフェイスの設定の保存（通信はしません）](docs/ec2-vpc-interfaces.md)、
  [セキュリティグループのルール（IPv4・IPv6・プレフィックスリスト・ほかのグループ。保存だけで通信は制限しません。CloudFormation のスタックの受信ルールは通信を制限し、仮想マシンの動作中にも削除できます）](docs/ec2-vpc-security-group-rules.md)、
  [EC2 管理 VPC の名前とタグの設定 API](docs/ec2-read-discovery.md#native-vpc-tag-editing)、
  [保存済みの EC2 管理サブネットの名前とタグの設定 API](docs/ec2-native-subnet.md#native-subnet-tag-editing)、
  [ネットワーク ACL のルール（IPv4・IPv6・ICMP）とネイティブサブネットの関連付け](docs/ec2-detached-network-acls.md)、
  [Elastic Load Balancing](docs/elb.md)（Lambda 関数と仮想マシンへの転送、CloudFormation、コンソールでの配置・リスナー・ターゲットの状態の確認とヘルスチェックパスの編集）、
  [Route 53](docs/route53.md)。
- **スケーリング：** [コンソールでスケーリングプランを作成し、DynamoDB テーブルの容量を確認する](docs/autoscaling-plans.md)。
- **構成の作成：** [CloudFormation](docs/cloudformation-rest.md)
  （`Fn::Select`、`Fn::Join`、`Fn::Split` などの[組み込み関数](docs/cloudformation-intrinsics.md)を使えます。新しいスタックの ID は AWS と同じく UUID で終わり、前に作ったスタックの ID は変わりません）、
  [SSM値パラメータ](docs/cloudformation-ssm-parameters.md)、
  [native IAM profile](docs/cloudformation-iam-profiles.md)、
  [固定SSM policy](docs/iam-ssm-managed-policy.md)。
- **ローカルAI推論（任意で有効化）：** [自分のOllamaで動くBedrock Runtime InvokeModel/Converse](docs/bedrock-runtime.md)と、
  [Claude Platform on AWSのmessages](docs/aws-claude-platform.md)（答えるのは手元のモデルで、Claudeではありません）。
  既定では無効です。クラウドへの代替接続、ストリーミング、ツール利用には対応しません。
- **他クラウド：** [Google Cloud Storage / Azure Blob Storage](docs/multicloud-storage.md)、
  [App Engine（Python 3.12 WSGIバージョン、トラフィック分割、ファイアウォール）](docs/gcp-appengine.md)、
  [Azure App Configuration](docs/azure-app-configuration.md)、[Azure Table Storage](docs/azure-table-storage.md)、
  [Azure Key Vaultの秘密と鍵](docs/azure-key-vault.md)（どれも公式クライアントで操作できます。ガイドは英語です）、
  [Google Cloudの画面](docs/gcp-console.md)、[Azureの画面](docs/azure-console.md)、
  [任意で有効化するSakura CloudのIaaS構成（サーバー・ディスク・スイッチ・NIC・パケットフィルタ。VMと通信はなし）](docs/sakura.md)、
  [任意で有効化するSakuraオブジェクトストレージ（S3互換のデータAPIを含む）](docs/sakura-object-storage.md)、
  [任意で有効化するSakura AppRunの構成（コンテナは動かさない）](docs/sakura-apprun.md)、
  [任意で有効化するVMware Cloud on AWSの構成（SDDC・クラスター・ホスト・タスク。vSphereは動かさない）](docs/vmware-cloud-on-aws.md)。
- **製品ごとの対応状況：** [Azure](docs/azure-product-status.md)、[Google Cloud](docs/gcp-product-status.md)。
  動くもの、設定の記録だけのもの、未着手のものの一覧（英語）です。
- **設定情報だけを扱うカタログ：** [AWS](docs/aws-catalog.md)、
  [Google Cloud](docs/gcp-catalog.md)、[Azure Resource Manager](docs/azure-catalog.md)([ARM テンプレートのデプロイ](docs/azure-catalog.md#arm-template-deployments)を含む)。
  ワークロードの実行、データプレーン、実クラウドへのリソース作成には対応しません。

サインイン後、<http://127.0.0.1:4566/_simulator/docs/> でAPIリファレンスを開けます。
exampleは静的な説明です。**Test Request → Send**で、ローカルの実APIに問い合わせます。
[APIの案内](docs/api-reference.md)と[SDK接続例](test/platform/README.md)に従い、ローカルの接続先と認証を指定してください。
実クラウドの資格情報は使わないでください。

## 他の人に使ってもらう前に

- 学習用であり、本番クラウドの代替ではありません。API・IAM・画面の挙動は限定的です。
  記載のないサービスや操作は未対応で、ロードマップは実装済み機能ではありません。
- Secrets Managerの値やKMSの鍵、Google Cloudの秘密、パラメーター、鍵、認証局の鍵は、ローカルのSQLiteに平文で保存します。
  Azure Key Vaultの秘密の値と秘密鍵、Azure App Configurationの値、Azure Table Storageのエンティティも、暗号化せずに保存します。
  実際の秘密情報の保管には使わないでください。
- **チームごとに別のプロセス・SQLite・operator token**を用意します。ユーザー認証、プロキシ経路の認可、
  IDに固定した参加者トークンの発行はホスト側の責務です。IAMのID選択やlocalhostへの接続だけではチームを隔離できません。
- Google Cloud Storage・Azure Blob・Azure Table Storage・Azure App Configuration・Azure Key Vaultの認可はローカルの所有者設定であり、Google IAM・Azure RBACではありません。
- `--allow-remote`はTLSやチーム隔離を追加しません。信頼できる認証付きプロキシの背後か、隔離したネットワークでのみ使ってください。
  同じOSユーザーからのファイルアクセスは防ぎません。
- サービス対応と問題対応は別です。問題を有効にする前に[問題対応表](docs/catalog.md)を確認してください。

参加者向けに運用する前に、[セキュリティ境界](SECURITY.md)を確認してください。

## 開発する

Rust 版では `/_simulator/v1/capabilities` の `services.catalog.enabledOperations` と `services.catalog.unavailableOperations` に、実行対象と未対応の操作をサービス別に示します。未対応の処理が必要な要求には HTTP 501 を返します。SDK の資料には未対応の操作も掲載しています。

Rust 版の Nova Act は名前と説明を持つ定義を作成、取得、一覧表示できます。実行レコードがある定義の削除には HTTP 501 を返します。エクスポート、ワークフロー実行、セッション、アクトには対応していません。WorkSpaces Web の `TagResource` はポータルのラベルだけを保存します。設定が関連付けられたポータルの削除には HTTP 501 を返します。ポータルは未完成のままで、ブラウザーセッションは提供しません。

Rust 版の WorkSpaces はイメージ参照とカスタムバンドルの登録、一覧、未使用時の削除に対応します。イメージはシミュレーターの時計で 2 秒後に利用可能になります。実データのコピーやデスクトップの作成は行いません。WorkSpace が参照するバンドルの削除は HTTP 501 です。Compute Optimizer はリージョンごとの Active と Inactive を保存し、同じ状態への更新では時刻を維持します。メンバー登録とインスタンス推奨には対応していません。

Rust 版の Lex V2 Models は、保存済みボットの番号付きバージョンを一覧表示し、未使用のバージョンを削除できます。エイリアスが参照するバージョンの削除は HTTP 412、参照確認を省く指定は HTTP 501 です。既存のレコードを対象とし、ボットのビルドや実行は行いません。

Rust 版の AWS Cloud Map では、ローカルの HTTP 名前空間を作成、取得、一覧表示、説明更新、削除できます。名前空間の操作記録と再試行用の記録は 24 時間保持します。タグは作成後に別途設定してください。GetService は保存済みの HTTP サービスを ID または ARN で取得します。サービスの書き込みと一覧、DNS、インスタンス操作は未対応です。
Rust 版の Application Auto Scaling は、同一リージョンに保存済みの DynamoDB の対象、追跡ポリシー、予定の定義を読み取ります。1 ページ（最大 50 件）を超える結果や継続トークン付きのリクエストには HTTP 501 を返します。ロールの作成、予定の実行、容量変更は行いません。
Rust 版の IoT SiteWise では、プロパティのないローカルの資産モデルと資産を作成、取得、一覧表示、削除できます。作成から 2 秒で有効になり、モデルの階層に沿って親子の関連付け、解除、一覧表示ができます。作成時のタグ、プロパティ定義、プロパティ値の操作は未対応です。プロパティ値が保存済みの資産の削除には HTTP 501 を返します。
Rust 版の Fraud Detector は既存のイベント型に検出器とモデルの定義を保存します。下書きは保存済みのルール版を参照し、式の評価、モデルの有効化、予測は行いません。Backup は復旧ポイントのない保管庫、プラン、保存済みの版を読み取り、ローカルの保管庫とプランのタグを扱います。復旧ポイントの集計や署名付き継続トークンが必要な場合は HTTP 501 を返します。

Rust 版のネイティブ CLI は CodeConnections のメタデータ操作12件と、`/_simulator/providers/gcp/sqladmin/v1` で Cloud SQL Admin v1 の9操作を扱います。`--code-connection name=https://example.invalid` は複数指定でき、指定した名前の GitHub 接続をローカルで利用可能にします。外部接続は行わず、トークンファイルの指定には対応しません。

移植中の Rust 版では、ネイティブビルドで `console` と対象のプロバイダーを有効にすると、認証後に参照専用の JSON を取得できます。`GET /_simulator/v1/catalog/aws` には `aws`、`GET /_simulator/v1/catalog/gcp` には `gcp`、`GET /_simulator/v1/catalog/azure` には `azure` が必要です。カタログは Go 版の API を説明しており、掲載された操作の中には Rust 版で未実装のものがあります。実行可能な範囲は対象ビルドの `GET /_simulator/v1/capabilities` と [移植の検証結果](https://github.com/susumutomita/TenkaCloudSimulator/issues?q=label%3Arust-port) で確認してください。

Python を有効にしたネイティブの Rust 版では、256 KiB までの ZIP から Lambda 関数を作成し、同期呼び出しやバッファ形式の関数 URL で実行できます。対応する S3 と SSM の操作には、関数のリージョンで保存済みの実行ロールを使います。CloudFormation でも `AWS::Lambda::Function` を作成できます。

Python を有効にしたネイティブの Rust 版では API Gateway の REST API も利用できます。ステージにデプロイすると Lambda プロキシを呼び出せます。ルートの変更は再デプロイ後に反映されます。

Rust 版の CloudFormation Query API では、`ValidateTemplate`、`CreateStack`、`DescribeStacks`、`DescribeStackEvents`、`GetTemplate`、`DeleteStack` を使えます。JSON または YAML を `TemplateBody` で直接送ってください。この版では `TemplateURL` を解決できません。スタックで作成できるリソースは `AWS::S3::Bucket`、`AWS::SSM::Parameter`、`AWS::IAM::Role`、`AWS::IAM::InstanceProfile`、`AWS::IAM::ManagedPolicy`、`AWS::Logs::LogGroup` です。IAM リソースには `CAPABILITY_IAM` または `CAPABILITY_NAMED_IAM` が必要です。IAM の名前を指定する場合は `CAPABILITY_NAMED_IAM` を使ってください。参加者トークンだけでは、スタックの詳細、イベント、テンプレートを取得できません。署名を検証した SDK 要求にも各操作の権限が必要です。 Query の本文上限は 1 MiB です。予約済みのローカル SDK 認証情報を使った署名付き要求には、先に認証処理の 256 KiB 制限が適用されます。 ネイティブ CLI は `AWS::CloudFormation::CustomResource` と `Custom::*` の作成・削除時にローカルの Lambda 関数を呼び出し、再起動時に未完了のスタックの処理を再開します。

Rust 版の AWS Application Migration Service（MGN）では、リージョンごとにアプリケーションとウェーブを各50件まで作成し、両者の関連付けと解除ができます。ソースサーバーが参照するアプリケーションと、アプリケーションが所属するウェーブは削除できません。これらの操作はデータの取り込みや移行を開始しません。

Rust 版の CloudWatch Logs では、AWS JSON 1.1 で `X-Amz-Target` の先頭に `Logs_20140328.` を指定します。ロググループとストリームの作成・一覧取得・削除、ログイベントの書き込みと取得、ロググループの保持期間の設定と解除ができます。

不具合の報告と要望はIssueで受け付けます。外部からのプルリクエストは受け付けていません。
詳しくは[参加のしかた](docs/CONTRIBUTING.md#日本語)を見てください。

- [ブラウザーから教材を始めるための要件案（Web 常設・教材リンク・学習記録）](docs/design/browser-learning-access.md)。

- [作業ルール](AGENTS.md)、[設計](docs/design/0001-go-standalone.md)、
  [並行開発](docs/contributing/parallel-development.md)、[開発状況](docs/development-status.md)。
- [CI・必要な検査](docs/ci.md)、[形式検査](formal/README.md)、
  [現在のCI結果](https://github.com/susumutomita/TenkaCloudSimulator/actions/workflows/ci.yml)。
  結果は検査した版にだけ適用されます。有限モデルの検査は、実装全体の証明ではありません。
- 再ビルド手順：[コンソール](tools/console/README.md)、[Scalar](tools/scalar/README.md)、
  [Python/WASI](tools/python/README.md)。開発用ツールはバイナリの実行時には不要です。

## Rust 版で今できること

Rust 版で AWS カタログ全体を有効にすると、認証後に取得できる `GET /_simulator/v1/capabilities` の `services.catalog` と `GET /_simulator/v1/catalog/aws` に同じモデルが並びます。操作数が 0 のサービスは資料の参照専用です。利用できる操作は `enabledOperations` で確認できます。

Rust 版 CLI はローカル KMS の対称鍵、エイリアス、権限付与、暗号化コンテキスト、削除予約にも対応します。鍵のデータは状態データベースに保存されるため、演習用のダミーデータだけを使ってください。

RDS の Query API ではインスタンスとクラスタの設定、スナップショット、パラメーターグループ、イベントを扱えます。認証付きのループバックで `--rds-private-postgres-topology` を指定すると、明示的に非公開とした単体の PostgreSQL の配置を EC2 の保存情報と照合します。この設定だけでは PostgreSQL は起動しません。Rust 版 CLI の Aurora SQL Data API は未対応です。

Rust 版 CLI では CloudFormation から `AWS::RDS::DBSubnetGroup` を作成・削除できます。同じスタック内の VPC に、2 つ以上のアベイラビリティーゾーンにまたがるサブネットを宣言してください。DB インスタンスには同じスタックの EC2 インスタンスが必要で、その仮想マシンが PostgreSQL 15 を動かします（[スタックのデータベース](docs/aws-rds.md#a-database-in-a-cloudformation-stack)）。

EC2 の起動スクリプトをオフラインで取り出すには、`rust/` で `cargo run --locked -p tenkacloud-simulator --example stack-user-data -- STACK TEMPLATE [Parameter=Value ...]` を実行します。公開 AMI のパラメーターはローカルで解決し、復号した UserData を実行せずに標準出力に書きます。

認証付きのループバックでは、DocumentDB クラスタとそのインスタンスが利用可能になると、クラスタの接続先に MongoDB クライアントから TLS で接続できます。演習用のアクセスキー ID とシークレットを使い、接続先のローカル CA で証明書を検証してください。接続には対象クラスタの `rds:ModifyDBCluster` 権限が必要です。エンジンが 8.0.2 より古い場合は `retryWrites=false` を指定します。

認証を有効にしてループバックで起動した Rust 版 CLI では、`GET /_simulator/v1/local-ports` でポート一覧、`GET /_simulator/v1/local-ports/ca.pem` で公開 CA 証明書を取得できます。Redis または Valkey を使う ElastiCache のクラスターとレプリケーショングループ、および MemoryDB クラスターには、一覧のポートから Redis クライアントで接続できます。ElastiCache と open-access の MemoryDB ではパスワードにシミュレーターのトークンを指定します。独自の ACL を使う MemoryDB では IAM ユーザー名と署名付きの接続トークンを指定します。TLS 接続ではこの接続に限ってローカル CA を指定します。

運営者の PATH に Git がある場合、`--code-connection demo=https://example.invalid` を指定すると、作成時または再起動時に GitHub 接続 `demo` が AVAILABLE になります。この処理ではリポジトリを取得しません。

## ライセンスとKumoへの謝辞

本体は[MITライセンス](LICENSE)です。同梱コンポーネントの原文LICENSE/NOTICEは
`/_simulator/licenses/`にあり、再配布時も保持してください。

[Kumo](https://github.com/sivchari/kumo)のメンテナーとコントリビューターの皆さまに感謝します。
MITで公開された取り組みを、サービス登録・ルーティング・SDK用エンドポイントの設計で参考にしました。
Kumoを実行時のバックエンドとしては使っていません。過去に一部を適合して利用した
[IAM](third_party/kumo-iam.json)、[API Gateway](third_party/kumo-apigateway.json)、
[CloudWatch Logs](third_party/kumo-cloudwatch-logs.json)、[KMS](third_party/kumo-kms.json)の出典を記録しています。
特定できた実行コードは、AWSの公開仕様に基づく独自実装へ置き換えています。
[元のMIT表記](third_party/KUMO-LICENSE.txt)と[レビューした置換範囲](third_party/independent-native-source.json)は保持しています。
これらはクリーンルーム開発や法的適合性の証明ではありません。
