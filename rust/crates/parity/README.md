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
再生・差分判定・モデル由来の要求生成は後続の S0-3 で扱う。
