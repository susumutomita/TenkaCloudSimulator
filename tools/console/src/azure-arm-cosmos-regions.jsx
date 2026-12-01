import React, {useId} from 'react';
import {useLocale} from './i18n.jsx';
import {savedCosmosRegions} from './azure-arm-cosmos-regions.mjs';

export default function AzureCosmosRegions({detail}) {
  const {t} = useLocale();
  const id = useId();
  const regions = savedCosmosRegions(detail);
  return <section className="azure-arm-cosmos-regions">
    <h3 id={id}>{t('Configured regions','構成済みのリージョン')}</h3>
    {regions ? <>
      <p>{t('Saved settings only. This simulator does not replicate data or perform failover.',
        '保存済みの設定のみを表示します。このシミュレーターはデータのレプリケーションやフェールオーバーを行いません。')}</p>
      <table aria-labelledby={id}>
        <thead><tr><th scope="col">{t('Region','リージョン')}</th><th scope="col">{t('Failover priority','フェールオーバーの優先順位')}</th>
          <th scope="col">{t('Zone redundancy setting','ゾーン冗長の設定')}</th></tr></thead>
        <tbody>{regions.map(row => <tr key={row.region}>
          <th scope="row">{row.region}</th>
          <td>{row.priority ?? t('Not set','未設定')}</td>
          <td>{row.zoneRedundant === null ? t('Not set','未設定') :
            row.zoneRedundant ? t('Enabled','有効') : t('Disabled','無効')}</td>
        </tr>)}</tbody>
      </table>
    </> : <p className="azure-message azure-error" role="alert">
      {t('The saved region settings could not be read from this response.','この応答から保存済みのリージョン設定を読み取れませんでした。')}
    </p>}
  </section>;
}
