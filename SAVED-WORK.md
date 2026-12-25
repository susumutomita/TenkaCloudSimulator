# 止めた作業の一覧(2026-12-25)

この枝は保存用です。main にはマージしません。各作業の先頭のコミットは、この枝の最後のコミットの親です。

続けるとき: `git fetch origin wip/saved-2026-12-25` の後に `git branch svc2/名前 SHA`。

| 枝 | SHA | Issue | 残っていること |
| --- | --- | --- | --- |
| `svc2/nsm` | `e6d36e2361e44852f4c4aa28725c10ef45263e41` | 245・230(PR 1126) | 評価の時間を短くする直しと、画面の画像の確認が残り |
| `svc2/claude-platform` | `6e1aafa4c70cd828699857d141471772db972184` | 164(PR 1136) | 検査は全部合格。所有者の確認待ち |
| `svc2/az-data` | `234465d3b0abfef759e499ab23764cdd25fe95e2` | 316(PR 1139) | 検査は全部合格。所有者の確認待ち |
| `svc2/gcp-messaging` | `23748bdd151540a72bb0112ceaea60bcce153139` | 317(PR 1140) | 検査は全部合格。所有者の確認待ち |
| `svc2/az-arm` | `d17d6143cbafcb0ab92198ce645a04a4984224cb` | 316 ARM テンプレートのデプロイ | レビュー済み。最後の検査だけ残り |
| `svc2/catalog-replaces` | `f0dc42892ec38318901c38c9fec6d825b42b5fce` | カタログの項目の置き換えの規則 | 最後の検査だけ残り |
| `svc2/medialive` | `49adc9a8c386fc0359e7618c6d898362ab6c102a` | 222 | 最後の検査だけ残り |
| `svc2/incident` | `544050c21c8f3cc5bbc02dc8b94105eac1c22ef8` | 211 | 最後の検査だけ残り |
| `svc2/fsx-nfs` | `dabb6bbc0cf9a1334933cfc6670c69b8618114b3` | 278 | 最後の検査だけ残り |
| `svc2/eks-console` | `c59ede9a6a72b7e75954d7d237e820bfe6d00479` | 273 の画面 | 最後の検査だけ残り |
| `svc2/wp-catalog` | `c3afc7f0602d662487470a8e233c4b6c39fa8467` | 43 | 最後の検査と、小さな直しが残り |
| `svc2/gcp-flow` | `ff00ad5eca14f88db0bce43cc5aec3d239ce1811` | 317 Workflows・Run functions・Eventarc | 最後の検査が残り |
| `svc2/az-search` | `f2e3a681ef9ae67e45c51184107cef0b165ade39` | 316 AI Search | レビューの直しの途中 |
| `svc2/az-cosmos` | `669e623f76c1071a49f3dac5873c27b45f3fae5d` | 316 Cosmos DB | レビューの直しの途中 |
| `svc2/az-logs` | `1da2de79c598a0313812198ac47c135b3e4a6338` | 316 Monitor のログ | 最後の検査と確認レビューが残り |
| `svc2/az-messaging` | `f8cebc5fe05e3c145ef972ae5f3486dc154cb791` | 316 Service Bus・Event Grid・Web PubSub | 検査とレビューが残り |
| `svc2/az-network` | `610877450076ba97f4e20a6aea0cfe3d6891c140` | 316 DNS・Load Balancer など | 検査とレビューが残り |
| `svc2/gcp-firestore` | `0ad2bf066c2cea0d90ddca40937b3b7e8be30eb9` | 317 Firestore・Logging・Monitoring | 検査とレビューが残り |
| `svc2/gcp-dlp` | `179011984d9b0c2adb75e0d5817b19019b4bba98` | 317 Sensitive Data Protection・Binary Authorization | 検査とレビューが残り |
| `svc2/vpc2` | `ca4b50ee90a161526bf345d19acaadbc775e31b1` | 605 の2つ目の束(Elastic IP・ENI など) | 検査とレビューが残り |
| `svc2/vpc3` | `4ff2692582bf37a056490d7846460629a0cdbfb8` | 605 の3つ目の束(NAT・ピアリングなど) | 作りかけ |
| `svc2/az-deploy` | `2e8b55818ba0a49ee4565156815b0f28ff6a8b1d` | 316 Policy・Logic Apps | 作りかけ |
| `svc2/az-functions` | `7c665ed93e2cee9e031400598ff462fc0c11616d` | 316 Automation・Azure OpenAI | 作りかけ |
| `svc2/az-more` | `251a8be1a0b7e3a41c8b7993b8e0d6281772e980` | 316 Container Registry・Files・Event Hubs | 作りかけ |
| `svc2/gcp-more` | `ed41b83beaf14c2687eff7312e92112d241dd0a0` | 317 Cloud Run など | 作りかけ(土台だけ) |
| `svc2/ebs-small` | `3b552667380af29651aa341cbe8245d114abac75` | 275 ごみ箱・スナップショットの設定 | 作りかけ |
| `svc2/rds-small` | `64f2902c39102861c5bdb3b9e9ea5b21a901b013` | 130 パラメーター・削除保護など | 作りかけ |
