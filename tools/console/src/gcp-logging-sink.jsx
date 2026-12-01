import React from 'react';
import {useLocale} from './i18n.jsx';
import {savedLoggingSink} from './gcp-logging-sink.mjs';

export default function GCPLoggingSink({detail}) {
  const {t} = useLocale();
  const settings = savedLoggingSink(detail);
  const literal = value => value === undefined ? t('Not set','未設定') : value === '' ? t('Empty','空文字')
    : <span style={{whiteSpace:'pre-wrap',overflowWrap:'anywhere'}}>{value}</span>;
  const flag = value => value === undefined ? t('Not set','未設定') : value ? t('Yes','はい') : t('No','いいえ');
  return <section>
    <h3>{t('Sink configuration','シンクの設定')}</h3>
    {settings ? <>
      <p className="gcp-storage-limits">{t('Saved settings only. The simulator does not route logs or evaluate filters.',
        '保存済みの設定のみです。シミュレーターはログの転送やフィルタの評価を行いません。')}</p>
      <dl>
        <dt>{t('Description','説明')}</dt><dd>{literal(settings.description)}</dd>
        <dt>{t('Destination','転送先')}</dt><dd>{literal(settings.destination)}</dd>
        <dt>{t('Inclusion filter','包含フィルタ')}</dt><dd>{literal(settings.filter)}</dd>
        <dt>{t('Disabled setting','無効化設定')}</dt><dd>{flag(settings.disabled)}</dd>
      </dl>
      <h4>{t('Exclusion filters','除外フィルタ')}</h4>
      {settings.exclusions.length ? <ol>{settings.exclusions.map((entry,index) => <li key={index}><dl>
        <dt>{t('Name','名前')}</dt><dd>{literal(entry.name)}</dd>
        <dt>{t('Description','説明')}</dt><dd>{literal(entry.description)}</dd>
        <dt>{t('Filter','フィルタ')}</dt><dd>{literal(entry.filter)}</dd>
        <dt>{t('Disabled setting','無効化設定')}</dt><dd>{flag(entry.disabled)}</dd>
      </dl></li>)}</ol> : <p>{t('No saved exclusions.','保存済みの除外フィルタはありません。')}</p>}
    </> : <p role="alert" className="gcp-storage-error">
      {t('The saved sink configuration could not be read from this response.','この応答から保存済みのシンク設定を読み取れませんでした。')}
    </p>}
  </section>;
}
