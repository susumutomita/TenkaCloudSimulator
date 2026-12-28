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
