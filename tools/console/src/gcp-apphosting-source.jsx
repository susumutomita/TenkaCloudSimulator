import React from 'react';
import {useLocale} from './i18n.jsx';

export default function GCPAppHostingSource({source}) {
  const {t}=useLocale();
  const title=t('Saved deployment source','保存済みのデプロイ元');
  const literal=value => value===null ? t('Not set','未設定') : value==='' ? t('Empty','空文字')
    : <span style={{whiteSpace:'pre-wrap',overflowWrap:'anywhere'}}>{value}</span>;
  return <section aria-label={title}>
    <h3>{title}</h3>
    <p className="gcp-storage-limits">{t('Saved configuration only. No repository is contacted and no rollout is shown.',
      '保存済みの設定のみです。リポジトリへの接続やロールアウトの表示は行いません。')}</p>
    {source.kind==='saved' ? <dl>
      <dt>{t('Developer Connect repository reference','Developer Connect のリポジトリ参照')}</dt><dd>{literal(source.repository)}</dd>
      <dt>{t('Root directory','ルートディレクトリ')}</dt><dd>{literal(source.rootDirectory)}</dd>
    </dl> : source.kind==='unset' ? <p>{t('No codebase is saved.','コードベースは保存されていません。')}</p>
      : <p role="alert" className="gcp-storage-error">{t('Saved source details could not be read.','保存済みのデプロイ元を読み取れませんでした。')}</p>}
  </section>;
}
