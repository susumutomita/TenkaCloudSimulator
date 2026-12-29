# tenka-parity

リポジトリのルートで Go 版と比較用のツールをビルドする。
機能一覧の更新方法は [Rust 化の設計記録](../../../docs/design/0012-rust-rewrite.md) にある。

```sh
GOTOOLCHAIN=go1.26.12 make build
make rust-build
tool=rust/target/release/tenka-parity
go_binary=dist/tenkacloud-simulator
"$tool" whole --left "$go_binary" --right "$go_binary"
```

## 実行ファイルを比べる

左右に同じパスを指定しても、別々の一時ディレクトリでプロセスを起動する。
CLI は終了状態、標準出力、標準エラーを別々に比べる。一部のサブコマンドは
`--help` でも終了コード 1 を返す。

HTTP では能力一覧、3 事業者のカタログ、API リファレンス、画面の配信内容を比べる。
静的ファイルのパスはビルド時に収集し、動的に生成される OpenAPI 文書は
左右の `index.json` に載った全モデルを取得する。JSON の差はパスに続けて
JSON Pointer で示す。数値の表記と配列の順序を保持し、オブジェクトのキー順は問わない。
HTML と CLI の差は最初に違う行、配信アセットの差は SHA-256 で示す。

毎回変わる次の箇所だけを除き、その旨を出力する。

- HTTP の `Date`。その他のヘッダーは同名の複数の値も含めて比べる。
- `console/` と `login` の `editor-style-nonce` と、同じ値を使う CSP の nonce。
  32 文字の Base64 とヘッダーの値が一致した場合に限る。
- Azure Table のエンティティの PUT、PATCH、DELETE で、末尾の
  `x-ms-version` と `If-Match` を並べる順序。Go の
  `internal/azure/internal/dataplane.Reference` が map から作るこの 2 項目は
  名前順にそろえる。各項目の内容や他の引数の位置は比べる。

標準と下記 7 オプション併用時の新しい SQLite ファイルを終了後に読み取り専用で開く。
`sqlite_master` の型、名前、対象の表、SQL（自動索引の NULL を含む）と
`startup.json` に記録する PRAGMA を比べる。一致すれば 0、差があれば
場所と左右の値を表示して 1 で終了する。

## Go 版のスキーマを書き出す

```sh
"$tool" schema --binary "$go_binary" --repo . --check rust/generated/schema
```

更新するときは `--check` を `--out` に替える。実行ファイルと同じ版の
ソースを指定する。専用の出力先を使うこと。`--check` は再生成した内容と
ファイル名を照合し、余分なファイルや欠落も報告する。

- `startup.json` は手元で表を追加できる 7 種類の起動引数と表の対応を記録する。
  標準、単独、併用の全 128 通りで SQLite を新規作成するので、確認に数分かかる。
  各条件で定義と作成順が一致することを確認し、重複する SQL は一度だけ保存する。
- `creation_order` の順で、`default.sql` と有効なオプションのファイルから
  それぞれ次の `statements` 文を読む。複数回現れるファイルは続きから読む。
  トリガー内にもセミコロンがあるので SQLite の文境界を使う。
  自動索引と `sqlite_sequence` は SQLite が作る。PRAGMA は別に記録する。
- `source-only.json` と `source-*.sql` は、操作や専用の実行環境を要する表の
  作成条件、出典、Go の SQL リテラルを記録する。起動で観測できなかった
  表名をすべて表示する。各機能を移す際に実際の操作後の定義と照合する。
  Entra の永続ディレクトリには専用のデータベースを使う。

## 既存の e2e の HTTP 通信と SQLite の内容を記録する

S0-3 の最初の段階。試験専用のデータを使ってローカルで実行する。
上と同じ手順でビルドし、`scripts/requirements-test.txt` の依存を入れてから、
`--` の後ろに既存の試験コマンドを渡す。

```sh
records=$(mktemp -d)
"$tool" record --binary "$go_binary" --out "$records/acm" -- python3 test/e2e/aws_catalog_fixtures.py acm
for test in s3_read_if_match ssm_batch_delete iam_instance_profiles dynamodb; do
    "$tool" record --binary "$go_binary" --out "$records/$test" -- python3 "test/e2e/$test.py"
done
```

`--out` は親ディレクトリが存在する新規パスにする。所有者だけが読めるディレクトリを
作り、再利用を拒む。記録は Git に入れない。試験コマンドが成功し、すべての起動の
記録がそろったときだけ、最後に起動番号の一覧 `index.json` を作る。
試験が意図した起動拒否も 1 回の起動として扱う。`launch.json` に `listening`、
`exit_code`、`signal` を記録してから終了状態を試験側へ返す。待ち受けを開始できなかった
場合は状態ファイルを開かない。

試験の `SIMULATOR_BINARY` にこのツール自身を指定する。試験が実行ファイルを
コピーし、空の PATH で起動しても、実体と記録先は環境変数の絶対パスで分かる。
試験の指定した数値ループバックで待ち受け、子の Go 版には同じ IP のポート 0 を指定する。
子が起動時に出力したポートへ通信をそのまま転送する。起動表示にある接続先は試験側の
アドレスに戻す。署名、Host、100 Continue、接続の再利用に手を加えない。
SIGINT、SIGTERM、SIGHUP を子へ渡し、終了を待ってから状態を読み取る。
Linux では親の強制終了時にも子が終了するように設定する。途中で強制終了された
起動の記録は不完全なので、試験が再起動に成功しても完了の印は付けない。

ECR のタグ設定や Cognito の画面機能のように、Host が実際の待受アドレスと
一致することを検証する場合は `record --direct-listener` を使う。この場合は Go 版が
直接待ち受ける。HTTP は記録対象外と表示し、起動情報と SQLite を記録する。
通常の転送ではこの条件が満たされないので、これらの機能の判定には使えない。
`entra-verification-fixture` は発行者の URL と待受先が一致する必要があるため、
自動的に直接待ち受ける。起動時の JSON から待受先だけを読み、トークンは保存しない。
直接待受で `SIMULATOR_BINARY_SHA256` も指定された場合は、試験が実行ファイルの
ダイジェストを確認できるように Go 版そのものを渡す。この場合は記録ができないため
`not-recorded.txt` に理由を残し、`index.json` は作らない。

起動ごとに `000001/` のようなディレクトリができる。

| ファイル | 読み方 |
| --- | --- |
| `launch.json` | 試験側のアドレス、オプション名、起動と停止の時刻、要求数、記録できなかったもの。同じ試験内で同じ状態ファイルやトークンファイルのパスを使うと、再起動後もそれぞれ同じ印が付く。 |
| `http.jsonl` | 1 行が 1 往復。メソッド、パスとクエリ、要求と応答のヘッダー、本文、トレーラー、HTTP ステータス。重複ヘッダーは順序を保つ。chunked の本文は連結する。`order` は要求の先頭を読んだ時刻で、起動と停止の時刻と同じ単調時計のナノ秒。 |
| `state.jsonl` | 読み取り専用で開いた SQLite の全表。各表の名前と列名に続いて、1 行ずつ列順の配列を出力する。空の表と重複行も残す。NULL、整数、浮動小数点のビット列、テキスト、BLOB を区別する。 |

UTF-8 で表せない値は `{"base64":"…"}` として残す。認証ヘッダー、Cookie、鍵、
トークンなどの試験用フィールドは、保存前に印に置き換える。Azure Key Vault の
秘密値や鍵の非公開フィールド、Google Cloud の Secret Manager と Parameter Manager の
ペイロードは、要求パスに応じて要求・応答の両方で置き換える。
SSM のパラメーターは操作名と個々の型を確認し、SecureString と型を省略した
上書きの値を置き換える。String と StringList はそのまま記録する。
Bedrock のモデル呼び出しと Q Business の ChatSync では入力と出力の本文を保存しない。
対応付けに使う乱数は試験ごとに変え、記録には残さない。
任意の文書やバイナリの中に埋め込まれた秘密を
識別できる仕組みではないため、実際のアカウント情報や利用者のデータを渡さない。

対象は HTTP/1.x とファイルを指定した SQLite。TLS と HTTP のアップグレード後の通信、
専用ポートはそのまま通し、記録対象外と表示する。インメモリ DB は終了後に読めないため、
`not_recorded` に明記する。起動ごとに送受信合計 128 MiB までをメモリに保持する。
Content-Length を満たさずにクライアントが送信を終える試験では、受け取った本文、
不足バイト数 `missing_bytes`、実際の応答を残す。上限超過、HTTP 応答の欠落や
未対応の符号化があれば失敗する。外部からの一時的な DB 操作
（SSM 試験で追加・削除するトリガーなど）は HTTP 記録に含まれない。
本文をマスクする前のバイト数は `body_bytes` に記録する。

## 同じ要求を送り直す

リポジトリのルートから実行する。必要なものは `make rust-build` で作った道具、
比較する 2 つの実行ファイル、既存の e2e を動かせる Python 3 環境。
`botocore` で署名し、ACM は `cryptography` で証明書と公開鍵を検査する。
どちらも試験用で、配布するシミュレーターには組み込まない。

```sh
tool=rust/target/release/tenka-parity
left=dist/tenkacloud-simulator
right=dist/tenkacloud-simulator
work=$(mktemp -d)
"$tool" record --binary "$left" --out "$work/s3" -- python3 test/e2e/s3_read_if_match.py
"$tool" replay --records "$work/s3" --binary "$right"
"$tool" replay --records "$work/s3" --binary "$left" --resume-with "$right"
"$tool" compare --services s3,ssm,iam,dynamodb,acm --left "$left" --right "$right"
```

`replay` は記録した起動、要求、終了を時刻順に処理する。チームごとに新しい状態と
試験用トークンを作り、記録の印が同じファイルだけ再利用する。通信先は起動した子が
知らせた 127.0.0.1 のポートに固定する。記録された Host は署名と機能判定用に保つ。
試験用の参加者、バージョン ID、ロール ID を含むページ送りの値、ARN、CSR などは、
先の応答で確認した対応を使ってから署名する。ETag は同じデータに対する一致を要求する。
`--resume-with` は各状態ファイルを最初に開くときだけ `--binary` を使い、同じファイルを
再び開くときに実行ファイルを切り替える。再起動がない記録はこの検査に使えない。

`compare` は左の実行ファイルで次の既存試験を記録し、右だけ、左から右、右から左の
3 通りで再生する。元の試験が設けた再起動の区切りをそのまま使う。

| サービス | test/e2e の試験 | 再生時の扱い |
| --- | --- | --- |
| s3 | s3_read_if_match.py | 通常とプロバイダー付きのパス、GET と HEAD、保持した版を区別する。 |
| ssm | ssm_batch_delete.py | fault-a と fault-b をまとめて消す 2 回のうち最初の呼び出しに、試験と同じ一時トリガーを設定し、直後に外す。 |
| iam | iam_instance_profiles.py | 下記のタグのエラーを含む。 |
| dynamodb | dynamodb.py | 数値の表記、条件付き書き込み、チームの分離と再起動を確認する。 |
| acm | aws_catalog_fixtures.py acm | Route 53 と Private CA の要求も送る。インポートには試験と同じ条件の新しい鍵と証明書を作る。 |

IAM の CreateInstanceProfile に未対応のタグを付ける試験では、Go のマップで先に
調べた項目がエラー文に入る。`compare` はこの要求だけ、基準と候補のそれぞれで
Key と Value の両方が出るまで最大 256 回観測する。項目ごとに HTTP 501、ヘッダー、
XML 全体を比較し、リクエスト ID がヘッダーと本文で一致することも検査する。
別の文言、3 種類目の応答、片方しか観測できない場合は失敗する。
単体の `replay` では `--reference "$left"` を付けると同じ検査を行う。省略時は記録と
1 回ずつ対応させるため、Go 同士でも先に調べた項目の違いが差分に出ることがある。

### 公式モデルから作る要求

`compare` は選んだサービスの既存試験に加えて、`model_cases` を一度記録する。
`scripts/requirements-test.txt` で固定した botocore 同梱の `service-2` を使う。
外部のモデルやクラウドのアカウントは不要。試験用の入力を SDK で検証・直列化してから、
モデルの必須項目、上限、型、通信上の名前を使って一度に一項目だけ変え、署名する。
これで SDK が送信前に入力を拒否したり、値の型を変換したりするのを防ぐ。

| サービス | 入力の例 | 上限と型の扱い |
| --- | --- | --- |
| s3 | PutPublicAccessBlock の必須 XML 本文 | BlockPublicAcls に真偽値以外を入れる。構成に文字列長の上限がないので ListBuckets の MaxBuckets を上限より 1 大きくする。 |
| ssm | GetParameter の Name | 文字数の上限を 1 超えた文字列と、JSON の数値を使う。 |
| iam | GetInstanceProfile の InstanceProfileName | 名前の長さを 1 超える。Query の型違いは ListInstanceProfiles の MaxItems に整数以外を入れる。 |
| dynamodb | DescribeTable の TableName | 文字数の上限を 1 超えた文字列と、JSON の数値を使う。 |
| acm | DescribeCertificate の CertificateArn | 文字数の上限を 1 超えた文字列と、JSON の数値を使う。 |

最初の起動で必須項目の欠落と上限超過を送る。同じ DB を開き直し、型違い、モデルにない項目の追加、
権限不足を送る。権限不足では入力を変えず、STS の GetCallerIdentity だけを許された試験用参加者で
呼び出す。送信先は起動したローカルプロセスに固定する。

`model_cases` の各再生結果には、操作と種類ごとに基準の Go が返した HTTP ステータスも載せる。
記録と操作名を照合し、各サービスに 5 種類が一度ずつあり、権限不足が 403、それ以外が 400 または
501 であることを確認する。例えば S3 の max-buckets は Go が未対応で 501 になる。
再生時はステータスの違いも含めて通常の試験と同じ規則で比較する。
この 5 種類はサービスごとの代表例で、一覧の全操作に対する入力の網羅率を表すものではない。

### 結果の読み方

標準出力の JSON に試験別、再生方法別の結果を出し、差があれば終了コードを 0 以外にする。
`operations` は HTTP 応答が一致した成功・失敗の回数。対象サービスの一覧にある未呼び出しの
操作は両方が 0。IAM の追加観測は `supplemental_iam_requests` に分け、試験の回数に足さない。
`differences` は操作名、起動と要求の番号、異なった項目。SQLite は終了時に全表・全行を
検査し、その起動の最後の操作名、表、行、列で示す。最後の操作が差の原因とは限らない。

`normalized` には適用した規則と項目を列挙する。時刻は形式と前後関係、HTTP Date との
相対差を調べる。ID と乱数は形と再出現時の対応を検査する。証明書は発行元との署名関係を
確かめ、エクスポートした秘密鍵を復号して公開鍵を照合する。CSR の署名も検証する。
マップから作る Route 53 のレコードは主キーで整列する。本文の長さが異なるときは各側の
Content-Length と本文長を照合し、本文自体も検査する。

`compare --out <新しいファイル>` は全試験で差がないときだけ基準の Go のコミットと結果を
書く。これには `go version -m` でコミットと未変更の状態を確認できる Go ビルドが必要。
結果に生の要求、応答、DB 行は含めない。S0-3 の 5 サービスの結果は
[`rust/parity/results/S0-3.json`](../../parity/results/S0-3.json) にある。

現時点の再生対象は上記の既存試験とモデルの試験で使う HTTP/1.x、数値ループバック、ファイルの SQLite。
未記録の通信、未知の起動オプション、途中で切れた要求、要求のトレーラー、置き換えられない
秘密値が必要な場合は再生を失敗させる。任意の記録の復元や並行実行の競合の再現には使わない。

## 移植の進み具合を調べる

```sh
"$tool" status
"$tool" status --markdown
"$tool" status --unit S3-data-01
"$tool" compare --unit S3-data-01 --left "$go_binary" --right "$go_binary" --out /tmp/control.json
"$tool" status --unit S3-data-01 --results /tmp/control.json
```

`status` は段階と単位ごとの件数を、`--markdown` は Issue 用の表を出す。
`--unit` は残りの項目名も出し、残りがあれば 1、なければ 0 で終了する。
`--repo` は調べる Go の checkout、`--inventory` はその版の一覧を指定する。
`main` にまだ Rust の道具がない場合も、移植側でビルドしたツールから
`inventory --repo ... --binary ... --out ...` と組み合わせて使える。
形式モデルの対応状況は `--rust-repo` で指定した側を調べる。
Go 単体を基準として測るときは `--repo ../go-main --rust-repo ../go-main` を指定する。

[単位表](../../parity/units.json) は #1232 の表を基にしている。
#1221 で追加された S4-09 に CloudShell、埋め込む起動用スクリプト、
SSM のデータチャネルを割り当てた。SSM のほかの操作は S2-03 に残る。
末尾の `/*` は再帰的に、それ以外の `*` はファイル名の中で照合する。
`*_test.go` は試験として数える。未追跡の Go ファイルも調べ、未所属や
複数の所属があればファイル名を出して止まる。Go ファイルの追加や変更があると、
その単位と、単位表の `after` をたどって依存する全単位の以前の再生結果は使えなくなる。

`compare --unit` は単位表の native と catalog のサービスだけを集計する。
既存の 5 サービスには上記の試験を、SQS、SNS、SimpleDB には次の専用試験を使う。
ほかのサービスには botocore の JSON と
REST JSON のモデルから、必須引数のない List 操作を選び、管理者と権限のない
利用者で実行する。Athena の履歴には既定のワークグループを用意する。
その作成時刻は HTTP の一覧と SQLite の両方で既存の時刻規則を適用する。
未実行の操作は 0 件のまま残る。再生用の試験がない単位はエラーになる。
各単位を移植するときに対象の要求を追加する。

#### S2-01 の IAM と STS の比較

`compare --unit S2-01` は既存の `iam_instance_profiles` と `model_cases` に
`iam_lifecycle` を加える。標準の [SDK](../../../scripts/requirements-test.txt) を使う。

```sh
"$tool" compare --unit S2-01 --left "$go_binary" --right "$rust_binary"
```

初回にユーザーと無効化したアクセスキーのメタデータ、ロール、信頼ポリシー、
インラインポリシー、ロールに付けた管理ポリシーとその 2 版を保存する。
再起動後にそれぞれを SDK で読み、STS の AssumeRole で外部 ID が合う場合と
違う場合を確かめてから、ロールとポリシーを削除する。SDK の操作名と HTTP
ステータスをプロキシの記録と照合し、単独再生と両方向の引き継ぎで全行を比較する。

`UpdateAccessKey` で送る識別子は、作成時の応答の伏せ字との対応と SQLite の
メタデータを照合する。CloudTrail のリソース配列でも同じ識別子を確認し、
ほかの値と順序をそのまま比べる。STS への署名に使うのは起動したローカルプロセスが
試験用に発行した管理者トークンだけで、外から渡した記録の `replay` では使えない。
発行された値は記録する前に伏せ、形と一対一の対応を検査する。

#### S2-08 の SQS 比較

`compare --unit S2-08` は一覧のモデル試験に加えて `sqs.py` を再生する。
既存の `test/e2e/sqs.py` と `sqs_batch_delete.py` の SDK と検査を使い、
全 10 操作の成功と IAM 拒否を記録する。最初の再起動で受信中のメッセージを
引き継ぐ。再生時も各再起動の前後でキュー、メッセージ、再配信ポリシーの
保存行を正規化せずに照合する。再配信直後は受信中が 1 件で、再度受信しても
空の応答になり、古い受領ハンドルで削除できないことを確認する。
次の再起動でキューとメッセージの削除を確認する。

メッセージ ID と受領ハンドルの長さ、一意性、再配信時の関係を確認し、
送信・作成時刻は応答の Date、再取得した属性、SQLite の各値と照合する。
一括削除では専用キューの行を期限切れにし、2 件目の削除を中止するトリガーと
無視するトリガーを順に再現する。両方で SQLite の行が変化せず、
トリガーを外すと期限切れの行も削除されることを検査する。
実時間での 60 秒の保持期限は引き続き既存の e2e で確認する。

#### S2-08 の SNS 比較

`sns.py` は既存の `sns_subscription_readback.check_sdk` を実行し、
続いて全 11 操作の成功と IAM 拒否を確認する。SQS を購読先に設定して
通知を発行し、受信前に停止する。再起動後に購読内容と通知を読み戻し、
受信確認、購読解除、トピックとキューの削除まで進める。
再起動の直前と直後でトピック、通知ポリシー、購読、発行、配信の 5 表と
通知ポリシーの連番を、生成された値を含めてそのまま照合する。

起動ごとの RequestId の連番を照合し、購読 ARN と発行 ID は XML、
後続の要求、SQLite で対応関係を維持する。通知の時刻が発行からキューへの
保存までの間にあることを確認する。受信時は双方で保存済みの本文と
その MD5 を照合し、SQS メッセージ ID は発行 ID と区別する。

#### S2-09 の DynamoDB と SimpleDB 比較

`compare --unit S2-09` は `dynamodb.py` と `model_cases` に加え、
`simpledb.py` で 2 チームに同じドメイン名・項目名で異なる値を保存する。
固定版 SDK の SigV2 で SimpleDB の全 8 操作の成功と IAM 拒否を確認する。
同じ参加者が DynamoDB の CreateTable でも拒否されることを確認する。
条件付き書き込みが失敗した後と再起動後に、属性と検索結果を読み戻す。
属性を部分削除し、ドメインを削除して一覧が空に戻るところまで再生する。

再生時は元の Query 本文のうち、伏せ字にしたアクセスキー ID と署名だけを
ローカル試験用の値で置き換える。応答 XML の RequestId は毎回異なる小文字の
16 進数 32 桁であることを両側で確認する。DomainMetadata 成功時の Timestamp は
整数秒で、同じ応答の HTTP Date との差が 1 秒以内であることと時系列を検査する。
ほかの XML はバイト単位で比較する。

#### S2-02 の S3 比較

`compare --unit S2-02` は `s3_read_if_match` と `model_cases` に加え、
`s3_lifecycle` を再生する。バケットの既定ストレージクラスを読み書きする
2 操作には、[専用の SDK](../../../test/e2e/requirements-s3-default-storage-class.txt)
が必要になる。標準の Python 環境は維持し、追加試験だけに専用の Python を指定する。

```sh
python3 -m venv rust/target/s3-sdk
rust/target/s3-sdk/bin/python -m pip install -r test/e2e/requirements-s3-default-storage-class.txt
export TENKA_S3_SDK_PYTHON="$PWD/rust/target/s3-sdk/bin/python"
"$tool" compare --unit S2-02 --left "$go_binary" --right "$rust_binary"
```

初回にバケット設定、コピー元とコピー先、未完了のアップロードとパートを保存する。
再起動後はそれらを SDK で読み、結合と中止、一括削除を行う。発行された
`UploadId` は 32 桁の小文字の 16 進数で一対一に対応付け、後続要求、XML、
SQLite の参照も照合する。開始時刻は小数部 9 桁の UTC 表記を検査し、既存の時刻の
比較規則に加えて SQLite と XML の間で同じ対応が続くことを確かめる。
既存の比較と同様、件数に含めるのは右側単独の再生結果だけで、両方向の引き継ぎも
それぞれ一致する必要がある。

`tools/awsmodels/versions.json` の newer に載るサービスは別のモデルが必要になる。
既存の Python SDK は標準の版を保ち、指定版からモデルだけを読み込む。

```sh
export TENKA_NEWER_MODELS="$PWD/rust/target/newer-models"
python3 -m pip install --no-deps --target "$TENKA_NEWER_MODELS" \
  "$(grep '^botocore==' test/e2e/requirements-newer-models.txt)"
```


#### S2-10 の WAFv2 管理 API 比較

`compare --unit S2-10` は `waf_native.py` で 2 チームに同名の Web ACL を作る。
各チームで台帳の 10 操作と GetRateBasedStatementManagedKeys の成功と
権限拒否を調べる。API Gateway のステージを関連付け、設定とタグ、関連付けを
再起動後にも確認する。ステージに対する通信は行わない。
更新前の LockToken を再度使った変更が拒否されることも確認する。

記録中の LockToken は伏せたまま、再生中だけチーム、ACL、版に対応付けて使う。
SQLite に残る ACL、関連付け、タグと API の応答を照合する。
API Gateway の準備と削除は WAF の操作数には含めない。

#### S2-11 の API Gateway 比較

`compare --unit S2-11` は `apigateway.py` で 2 チームに同名の REST API を作る。
各チームで管理 API の 16 操作すべてについて運営者の成功と参加者の権限拒否を確認する。
再起動後にリソース、メソッド、デプロイ、ステージを読み戻し、削除後の一覧も確認する。
Lambda プロキシは統合先 URI と要求パラメーターの保存を検査し、関数は呼び出さない。

ID は作成応答からだけ対応づける。作成時刻は HTTP Date とのずれとミリ秒精度を検査し、
ステージの初回更新時刻が作成時刻に一致することも確かめる。API、デプロイ、ステージの
保存文書と再取得した文書をそれぞれ作成応答に照合する。リソースの親子関係とデプロイ時に
固定したリソース一覧は、対応づけた ID を置き換えて SQLite の保存内容を比較する。

#### S2-07 の Lambda 比較

`compare --unit S2-07` は `lambda_native.py` で、台帳の全 13 操作に対する
運営者の成功と権限のない参加者の拒否を 2 チームで確認する。固定の Python
ハンドラーを ZIP で作成し、コード更新と再起動をまたいで実行結果を調べる。
関数 URL は生成された ID だけを使い、ローカルのシミュレーターへ送る。
必要な 2 つの権限を付与する前、付与後、再起動後、片方の削除後の順に
HTTP 403、200、200、403 を検査する。実行用の記録はこの比較内でのみ登録する。

関数とポリシーのリビジョン、URL の ID と時刻、関数の更新時刻を各チームの
応答と SQLite の行で照合する。再起動で同じリビジョンの時刻が変わった場合も
差分にする。関数、URL、権限を削除した後の SQLite も比較する。

#### S2-12 の EC2 比較

`compare --unit S2-12` は `ec2.py` でネットワーク 36 操作と EBS 8 操作を
別々に実行する。台帳の EC2 ネイティブ操作には S2-21 のルートテーブルと
S2-22 の ACL・セキュリティグループも含まれる。各手順で 2 チームを作り、
同じ要求を権限のない参加者と運営者から送り、再起動後に設定と参照先を
読み戻して削除する。EBS のコピーはシミュレーター内部で完結し、
SDK が署名付き URL を生成しないよう未使用のループバック URL を渡す。

冪等性の検証には両チームで同じ固定の ClientToken を使う。記録では伏せ字にし、
再生では出現順と対応の一意性を検査してこの固定値を復元する。
ルートテーブルと ACL の作成要求は、削除後も SQLite に残る 2 種類のハッシュを
両側の VPC ID と固定値から再計算して照合する。EBS は XML のミリ秒表記と
保存 JSON の RFC3339Nano 表記をそれぞれ検査し、同じ資源の同じ時刻が
変更・再起動を通じて変わらないか照合する。

#### S2-06 の CloudWatch、Logs、Auto Scaling Plans 比較

`compare --unit S2-06` は `monitoring.py` で 2 チームの SDK 操作を記録する。
チームごとに台帳の 18 操作すべての成功と権限拒否を照合し、同じ SQLite
ファイルを再度開く。再起動後にメトリクスの合計と件数、アラームの状態、
ログの本文と取り込み時刻、スケーリングプランの下限、DynamoDB の実際の
読み込み容量を確認する。補助の DynamoDB 操作は 18 操作に含めない。

クライアントが指定した時刻は変更しない。ログの生成・取り込み時刻とプランの
作成・更新時刻は、チーム別に応答と保存値のミリ秒を対応づける。
アラームはデータのない別のメトリクスに設定し、再起動後に初めて評価する。
作成時の SQLite に記録した設定時刻と状態遷移時刻を読み戻し、
評価区間が更新時刻の直前に完了した UTC の 1 分間であることを両側で検査する。

#### S2-03 のスタンドアロン SSM の比較

`compare --unit S2-03` は既存の一括削除試験とモデル試験に加えて、
`ssm.py` で独立した 2 チームに同じ操作を送る。実際に SDK が送った操作名と
受信した HTTP ステータスを記録し、各チームの HTTP 記録で署名対象サービス、
POST 先、JSON 1.1 の Content-Type と AmazonSSM のターゲットを照合する。
パラメーター 7 操作と文書管理 7 操作には成功と拒否の両方を要求する。
文書は 2 版を保存し、既定版と最新版を再起動前後に読み戻す。定義内の手順は実行しない。

書き込み時の HTTP Date と照合した更新・作成時刻を、名前と版ごとに保持する。
日時以外の SSM 応答本文はバイト単位で比べる。再読時の日時と SQLite の
REAL 列のビット列が各実行の初回値と一致することも確認する。
再起動後の読み戻しと削除を Go から Rust、Rust から Go の両方向で比較する。

次の 8 操作は、ゲストを保持しないスタンドアロン環境では参加者の拒否応答
（HTTP 403）のみを確認する。対話セッションには StartSession、ResumeSession、
TerminateSession、コマンド実行には SendCommand、GetCommandInvocation、
ListCommands、管理対象ノードの在庫には PutInventory と ListInventoryEntries が
該当する。各操作の成功件数は 0 のままなので、この記録だけでは S2-03 は完了しない。

#### S2-13 の Route 53 と ELB の比較

`compare --unit S2-13` は `routing.py` で独立した 2 チームを起動し、
Route 53 の 8 操作と ELB v2 の 13 操作を SDK から実行する。
各操作の権限拒否も記録する。ELB には EC2 API で作った VPC、
サブネット 2 個とセキュリティグループを使う。登録先の ALB には
固定応答のリスナーを設定し、対象グループは上流のリスナーに接続しない。
再起動後に DNS 応答と登録状態を読み、資源を削除する。

作成応答で対応づけた ID から VPC の関連 ID と ALB の DNS 名を両側で
計算する。生成 ID を含む主キー順に合わせるため、配置参照と ACL 関連付けの
2 表では記録側のキーを変換して並べ、保存 JSON の SubnetZones も変換後の
キー順で比較する。対象の初回確認予定秒は登録時の HTTP Date と照合する。
補助の EC2 操作は S2-13 の操作数には含めない。

#### S2-15 の CloudFormation の比較

`compare --unit S2-15` は独立した 2 チームで、署名付き SDK の
ValidateTemplate、CreateStack、DescribeStacks、GetTemplate、
DescribeStackEvents、DeleteStack を実行する。各チームについて、6 操作の
成功と権限拒否を SDK と HTTP の両方で照合する。SSM パラメーターを含む
スタックを保存し、再起動後も出力、テンプレート、タグ、イベントが一致する
ことと、削除後の世代別履歴を確認する。

作成時のスタック ARN とイベントの読み戻しで得た ID を一対一に対応づける。
作成時刻とイベント日時は対応する書き込みの HTTP Date に照らして確認し、
再読時と SQLite 上では最初に観測した表記まで一致することを求める。
パラメーターの更新時刻は資源作成の開始・完了イベントの間にあることを
ミリ秒単位で確認する。スタックの操作実績として集計し、個々のリソース型の
Create、Update、Delete の証拠には加算しない。

### 証拠の入力

既定の入力は `rust/parity/results/`。完了フラグは保存しない。
`compare` と `whole` の Rust 比較結果には `--rust-repo` のクリーンな HEAD を記録する。
測定の前後で版が変わると保存せず、集計時に版が違う記録も採用しない。
Rust 版の結果の保存には、同じ版の Cargo でオフラインで再ビルドできる環境が必要。
別の出力先 `rust/target/parity-verify/<SHA>` でビルドした release バイナリと
比較対象の SHA-256 が一致した場合に限って Rust の版を記録する。
SQLite の表ごとに定義、索引、トリガーを安定した順で SHA-256 にまとめて比較する。
以前の列名と行だけの記録は条件付きの表の移植証拠には使えない。

- `<単位>.json` は `compare --unit <単位> --out ...` が作る。既定の左右は
  `dist/tenkacloud-simulator` と `rust/target/release/tenkacloud-simulator`。
  通常の再生と両方向の引き継ぎで差がなく、操作の成功と失敗が各 1 件以上で
  移植済みになる。引き継ぎの分は加算しない。CloudFormation の型は
  `<型>:Create`、`<型>:Update`、`<型>:Delete` の成功をすべて必要とする。
  Go 同士の対照試験には一時ファイルを使い、`--results ファイル` で明示して調べる。
  対照試験を単位の結果に混ぜるとエラーになる。S0-3 の対照記録は日次確認で使う。
- `whole.json` は `whole --left ... --right ... --out ...` が全体の一致後に作る。
  一致を確認した表とトリガーの名前を記録する。起動時にない表には、その表が
  実際に作られ、再生と引き継ぎで一致した単位の記録も必要になる。
  オプションには選択先の機能の証拠も必要。複数の単位にまたがる Go package は
  全部の所属単位が完了するまで残す。package だけの単位には Rust での試験記録を使う。
- `checks.json` は `go_commit`、試験ランナーの出す `tests` 配列
  （`category`、`name`、`rust_commit`、`exit_code`）と S7 の個別確認結果
  `reviewed`（一覧と同じ分類ごとの名前の配列）。S7 の個別確認にはトップレベルの
  `rust_commit` も記録し、`go_commit` と合わせて両方の HEAD が一致する場合だけ使う。
  文書や workflow だけを変えた場合も確認し直す。試験は終了コード 0 と
  `--rust-repo`（既定は現在のディレクトリ）の HEAD との一致を必要とする。
  Rust が取り込む Python 資産なども含め、結果の保存先以外に未コミットの変更がある場合は記録を受け付けない。Go の試験や `test/` の変更後も再実行を必要とする。
  画面の試験や S7 の確認を API 操作の証拠としては使えない。
- 形式モデルは `formal/models.json` の `source_scope` と実在する Rust ソースを照合する。

### 日次確認

`rust-parity.yml` は UTC 03:17 と手動実行時に、移植側と Go の `main` を
別々に取得する。GitHub の定時起動と手動起動には既定ブランチへの workflow の登録が必要。
移植側のルートから次のコマンドで書き込みなしに測定できる。

```sh
python3 rust/parity/daily.py measure ../go-main /tmp/parity.md
```

`../go-main` には同じリポジトリのビルド済みの `main`、移植側には履歴と
`make rust-build` の出力が必要。Go 同士の対照試験と、結果ファイルがある
移植単位の Go・Rust 比較をやり直す。Rust の実行ファイルがある場合は全体比較も行い、
今回生成した記録と main の一覧で進捗を集計する。結果の投稿だけに `GH_TOKEN` を渡す。
[#1261](https://github.com/susumutomita/TenkaCloudSimulator/issues/1261)
の 1 コメントを更新し、差がない場合と内容が前回と同じ場合は書き込まない。
前回が「要確認」のときは、差のない正常な実行でも同じコメントを一度だけ更新して復旧を伝える。
再生に差があるときは、ジョブのログに試験名、再生方向と HTTP の比較箇所または
SQLite の表・行番号・列名を出す。SQLite の差に付く操作名は終了前の最後の操作で、
その操作が差の原因とは限らない。応答の内容や行の値は出力しない。

## AWS カタログの定義を書き出す

リポジトリのルートで次のコマンドを実行する。Go の関数名と行番号を再現するために
CI と同じ Go とビルド設定を使う。正規表現の比較には `rust/` の固定版の Rust が必要。

```sh
GOTOOLCHAIN=go1.26.12 CGO_ENABLED=0 go run -trimpath ./tools/catalogspec
```

`-check` を付けると、書き換えずに生成物の不足、古い内容、廃止されたサービスの
ファイルを検出し、操作名を `rust/parity/inventory.json` の `aws.catalog.ops` と照合する。
`make rust-check` もこの確認を行う。操作を変更したときは一覧も再生成する。

- `rust/generated/catalog/<Model>.json` に `catalog.Services()` の定義を 1 サービスずつ書く。
  キーは Go のフィールド名で、構造体のゼロ値は省略する。配列の順序、空の配列やマップ、
  要素のゼロ値は保つ。非公開フィールドがあれば処理を止める。
  資源の `Aliases` は入力項目名 `Input` と保存先の項目名 `Stored` の組を入力項目名順に並べた配列。
  どちらも項目名であり、利用者が指定した値は含まない。
- 関数の値は定義の中の位置を示す ID にする。たとえば `ivs.CreateChannel.handle` は
  IVS の CreateChannel 操作の Handle。資源は Resources と Kind、質問は Questions と Path
  で区別する。`rust/generated/catalog-functions.jsonl` で ID から Go の関数名と実装位置を引ける。
  同じ関数から作ったクロージャーにも別々の ID が付く。実装と引数の移植は各サービスで行う。
- `rust/generated/catalog-patterns.jsonl` は、Go が読み込んで調整したモデルの文字列制約と、
  サービスを宣言するファイルのパッケージ変数にある正規表現を対象にする。
  前者は Go と同じく全文一致、後者は文字列中の検索を表すため前後に `(?s:.*)` を付ける。
  `locations` はモデルと型の名前、または宣言のファイルと行。動的に作る式やキャプチャの内容は比較しない。

Go が展開した文字クラスを含む式と元の式を Rust で読み、受理する文字列の違いをオートマトンで探す。
`go-matches` と `rust-matches` の行には、示した側だけが一致することを実際の両ライブラリで
確認した入力 `witness` がある。`unsupported-go`、`unsupported-rust`、`unsupported-both`
はそれぞれ Go だけ、Rust だけ、両方でコンパイルできなかった式。Go のモデル検証は
コンパイルできない制約を適用しない。非 ASCII 文字を扱う式に Unicode 単語境界がある場合や
比較用キャッシュの上限に達した場合は、一致とみなさず生成を止める。

## AWS Emulator との分担表を作る

[公式の AWS Emulator](https://github.com/aws/aws-emulator) をこのリポジトリの外に
チェックアウトし、リポジトリのルートで実行する。基準は
[`4c9743d`](https://github.com/aws/aws-emulator/commit/4c9743d7c1b7efd19362b32de69df9a4a87cb06d)。
公式の起動、ビルド、ダウンロードは行わない。CI にも公式のソースは不要。

```sh
make rust-build
tool=rust/target/release/tenka-parity
"$tool" official-ownership --official ../aws-emulator
```

`rust/parity/inventory.json` の AWS 操作を、公式の各サービスの SDK 名と操作名で照合する。
カタログは Go 側のモデルの `metadata.serviceId` と、前節で書き出したサービス別の
JSON を使う。定義と一覧で操作名が異なる場合は、両方を更新してからやり直す。
公式では `services/*/src/ops/` 直下の `mod.rs` 以外の Rust ファイルを調べる。
操作名は `const NAME`、宣言がないときはファイル名と `OPERATIONS.md` から求める。
行頭に `//! SCAFFOLDED, NOT IMPLEMENTED:` があるものだけを未実装と数える。

出力先は `rust/generated/official-ownership.json`。別の場所には `--out <ファイル>` で書ける。
`official_commit` は公式の HEAD、`official_dirty` はその `services/` に未コミットの
変更があるかを示す。基準として残す表は変更のない checkout で作る。

- `operations` はカタログと個別実装を分け、両方にある操作、公式が未実装とする操作、
  公式の操作ファイルに見つからない操作を列挙する。名前の一致だけでは応答の互換性は分からない。
- `resources` はカタログをサービスと `Op.Resource` でまとめ、指定のない操作は
  サービスごとの `(service)` にまとめる。公式がすべて実装していれば `official`、
  1 つも実装していなければ `tenka`。一部だけなら、判断が入るまで `未定` とする。
- `cross_references` は持ち主が異なる資源の組、`pending_references` は別のグループを参照し、
  少なくとも片方が未定の組。`Parent`、`ParentService`、`AlsoParent`、`Refs`、`RefIDs`
  をたどり、参照元と参照先の組ごとに根拠を `via` にまとめる。直接名前を指定する操作がない
  種類はサービス全体のグループで照合する。関数本体が動的に作る参照は調べない。

`rust/parity/official-decisions.json` は S5-01 でメンテナーと決めた内容を記録する配列。
各要素には `service`、`resource`、`owner`（`official` または `tenka`）、`reason` を指定する。
一部実装で `official` を選ぶと、欠けた操作を Tenka が補う。公式の版が変わって全操作が
実装済み、またはすべて未実装になった種類には以前の判断を適用しない。

公式の別の版を調べるときは、同じ Simulator の一覧と定義を使って次を実行する。
表を上書きせず、持ち主が変わった種類だけを JSON で標準出力に出す。変化がなければ `[]` になる。

```sh
"$tool" official-ownership --official ../aws-emulator-next \
  --diff rust/generated/official-ownership.json
```
