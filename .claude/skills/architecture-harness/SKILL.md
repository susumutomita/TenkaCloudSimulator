---
name: architecture-harness
description: Go Simulatorのarchitecture/quality gateを確認する。
---

AGENTS.mdとdocs/design/0001-go-standalone.mdを読み、core/provider/AWS/serverの依存方向を確認する。
`make before-commit`を実行し、変えた操作をビルドしたシミュレーターで一度動かす。model変更なら`TLA_JAR=/path/to/tla2tools.jar make formal`も実行する。
このrepoには旧TypeScript architecture-harness.tsは存在しない。未実行の検査を成功扱いしない。
