# Rust 版の導入と Go 版との照合

2026-12-28 に [要件と設計 #1214](https://github.com/susumutomita/TenkaCloudSimulator/issues/1214)
で決定した。TenkaCloud がシミュレーターの全機能を同じプロセスで使えるようにする。
同じ部品から、単体で使える実行ファイルも作る。
[設計 0001](0001-go-standalone.md) は、現在配布している Go 版の決定として残す。

## 移行中の決まり

| 決定 | 内容 |
| --- | --- |
| D1 | AWS 公式の Emulator が実装している操作も Rust に移す。公式の Emulator を起動できない環境でも使えるようにする。 |
| D2 | 公式の Emulator を使う場合は別プロセスかコンテナで起動する。そのコードは取り込まない。 |
| D3 | 画面は既存の JavaScript と画面試験を引き継ぐ。 |
| D4 | TenkaCloud 側の小さい Simulator は、Issue 3756 の修正後に VM 部分を、載せ替え時に残りを外す。このリポジトリの移行作業では S8-1 まで触れない。 |
| D5 | Go 版の開発を続ける。移行中に増えた機能も照合対象に加える。 |
| D6 | 全機能がそろって切り替えるまで、配布を続けるのは Go 版だけとする。 |

Go のコードと既存の CI はそのまま維持する。状態ファイルと鍵の引き継ぎ、TenkaCloud への
組み込みと動作確認を終え、S8 でメンテナーが明示的に承認した後に限り Go 版を削除できる。
作業の単位と順番は [#1225](https://github.com/susumutomita/TenkaCloudSimulator/issues/1225) に従う。

## 配置と確認

`rust/` は Cargo workspace とし、`rust/crates/` に crate を置く。
最初の `parity` は開発用の `tenka-parity` を作る。
以後、組み込み用の `tenka-simulator`、単体の `tenkacloud-simulator`、
状態と権限、通信、事業者別の処理、実行環境、画面の配信を担う crate を段階的に加える。
状態や権限を扱う Rust ファイルは、対応する Go ファイルを指すモデルの
`source_scope` に追加する。Rust 用の `rust.yml` は任意の確認とする。

`make rust-build` はリリース用の設定でローカルにビルドする。
`make rust-check` は固定した Rust 1.97.0 と cargo-deny（CI では 0.22.3）で
書式、lint、型、試験、依存関係とライセンスを確認する。

## Go 版の一覧を更新する

リポジトリのルートで、調べる checkout と同じ版からビルドした実行ファイルを指定する。
`--check` は追加を `+`、削除を `-` で種類と名前ごとに表示し、差があれば終了コード 1 を返す。
更新するときだけ `--check` を `--out` に替える。

```sh
GOTOOLCHAIN=go1.26.12 make build
cargo run --manifest-path rust/Cargo.toml -p tenka-parity -- inventory \
  --repo . --binary dist/tenkacloud-simulator --check rust/parity/inventory.json
```

Git の追跡ファイルを対象に、作業ツリーの内容と実行ファイルの出力から一覧を作る。
標準設定と任意の事業者を有効にした設定で別々に起動し、各回の状態とトークンは
一時ディレクトリに隔離する。接続先は起動したプロセスが知らせたループバックのポートに限る。

`rust/parity/manual.json` は条件分岐から読み取ったパスと、確認した各ソースの SHA-256 を持つ。
「読み直し」が出たら、対象の分岐を確認してパスとハッシュを一緒に更新する。
EC2 メタデータは `72ef733` と `1a816f0` で応答の TTL 処理が異なるが、
同じ 5 パスを扱うことを確認したので両方のハッシュを記録した。
`rust/parity/excluded.json` はメンテナーが移行対象外と決めた項目用で、現在は空。
Rust 移行で新設した workflow、Make ターゲットとこの設計記録は名前を指定して一覧から除き、
実行時に除いた名前を表示する。
