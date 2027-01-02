# Rust 版の利用範囲

Rust 版は移植中です。チームの演習環境では、各ゴールの実行結果を確認するまで公開済みの Go 版を使ってください。

## AWS、Google Cloud、Azure の API 資料

**移植中の Rust 版では、カタログから生成した OpenAPI 文書、操作一覧、サンプルは参照専用です。** 文書中の対応範囲、ローカル URL、Scalar の送信例は比較元の Go 版を説明しています。Rust 版で文書を開けても、記載された操作を実行できるとは限りません。未実装のプロバイダー操作は HTTP 501 を返すことがあります。

Rust 版で動く範囲を確認するには、対象のビルドで認証後に `GET /_simulator/v1/capabilities` を呼び、対象サービスの操作と実行条件を確認してください。操作ごとの互換性は [rust-port の各 Issue](https://github.com/susumutomita/TenkaCloudSimulator/issues?q=label%3Arust-port) に記載したコミット、Go 版との比較、既存試験の結果で確認できます。カタログの件数は移植済み操作の件数に含めません。

## 起動オプションの確認

`rust/target/release/tenkacloud-simulator --help` で起動オプションを確認できます。表示するのは、この版で使えるオプションだけです。Go 版にあってまだ使えないオプションとコマンドは `rust/crates/cli/src/unported.rs` にあり、指定すると `unsupported` で終わります。起動時には、プロジェクト名、メンバー識別子、ローカル接続先などを検査します。`--bedrock-model` は、ローカルのモデルを使うサービスの移植が終わった ID だけを受け付けます。設定の検証には、不正な値を指定したときの終了状態と標準エラー出力に加え、起動後にその設定が影響する API の実行結果も使ってください。

## 比較するとき

リポジトリのルートで `make rust-check` を実行すると、ビルド、ルール層の依存関係、テストとライセンスを確認できます。API 資料の配信と操作の実行は別々に検証してください。

- `tenka-parity whole` は起動、保存形式、画面や資料を含む共通の応答を比較します。
- `tenka-parity compare --unit <単位番号>` はその単位に登録された要求を再生して応答と保存結果を比較します。再生対象が登録されていない場合は、差分 0 と判定できません。
- `SIMULATOR_BINARY` に検証する Rust 実行ファイルの絶対パスを指定して、対象の既存 e2e を実行します。
- `scripts/go_rust_compare.py` は Go 版と Rust 版を並べて起動し、同じ要求を両方に送って応答を比べます。ID や時刻のように毎回変わる値は組にして扱うので、値が違うだけでは差になりません。既存の e2e をそのまま使えます。

```sh
export GO_SIMULATOR=/絶対パス/go版 RUST_SIMULATOR=/絶対パス/rust版
export SIMULATOR_BINARY=$PWD/scripts/go_rust_compare.py COMPARE_LOG=/tmp/compare/kms.jsonl
python3 test/e2e/aws_catalog_fixtures.py kms
python3 scripts/go_rust_compare.py --report /tmp/compare/*.jsonl
```

最後の行の `remaining` は、Rust 版が提供する AWS カタログの操作のうち、Go 版と同じだとまだ示せていない操作の数です。Rust 版に無い操作を Go 版が実行したときは、Go 版のデータベースを Rust 版へ写してから続けるので、作成が無いサービスでも、読み取りや更新を同じデータの上で比べられます。保存されない状態（動いているコンテナなど）は写りません。`behind` は、写さなかった記録で、無い操作より後に出た差です。

## macOS での SDK 用 HTTPS ビルド

macOS では CLI のビルドに openssl-sys が検出した OpenSSL を使います。Homebrew の場合は `brew install openssl@3` で用意できます。`make rust-build` と `rust/` での Cargo ビルドは `.cargo/config.toml` で OpenSSL を静的にリンクします。ほかの OS では Cargo が同梱の OpenSSL ソースをビルドします。
