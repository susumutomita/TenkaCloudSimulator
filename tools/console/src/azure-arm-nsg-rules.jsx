import React, {useId} from 'react';
import {useLocale} from './i18n.jsx';
import {savedNetworkSecurityRules} from './azure-arm-nsg-rules.mjs';

const columns = [
  ['Priority', '優先度'], ['Name', '名前'], ['Protocol', 'プロトコル'],
  ['Source', 'ソース'], ['Source port ranges', 'ソース ポート範囲'],
  ['Destination', '宛先'], ['Destination port ranges', '宛先ポートの範囲'], ['Action', 'アクション'],
];

function values(items) {
  return items.some(value => value.trim() !== '') ? items.join(', ') : '—';
}

function DirectionRules({title, rows, t}) {
  const id = useId();
  return <section>
    <h3 id={id}>{title}</h3>
    {!rows.length ? <p>{t('No saved custom rules in this direction.', 'この方向に保存済みのカスタム規則はありません。')}</p> :
      <div className="azure-table-scroll azure-arm-nsg-scroll" role="region" aria-labelledby={id} tabIndex={0}>
        <table aria-labelledby={id}>
          <thead><tr>{columns.map(([en, ja]) => <th key={en} scope="col">{t(en, ja)}</th>)}</tr></thead>
          <tbody>{rows.map(rule => <tr key={rule.name}>
            <td>{rule.priority}</td><th scope="row">{rule.name}</th><td>{rule.protocol.toUpperCase()}</td>
            <td>{values(rule.source)}</td><td>{values(rule.sourcePorts)}</td>
            <td>{values(rule.destination)}</td><td>{values(rule.destinationPorts)}</td>
            <td>{rule.action === 'Allow' ? t('Allow', '許可') : t('Deny', '拒否')}</td>
          </tr>)}</tbody>
        </table>
      </div>}
  </section>;
}

export default function AzureNSGRules({detail}) {
  const {t} = useLocale();
  const rules = savedNetworkSecurityRules(detail);
  if (!rules) return <p className="azure-message azure-error" role="alert">
    {t('The saved security rules could not be read from this response.', 'この応答から保存済みのセキュリティ規則を読み取れませんでした。')}
  </p>;

  return <div className="azure-arm-nsg-rules">
    <p>{t('Saved custom rules only. Network traffic is not simulated; default and effective rules are not shown.',
      '保存済みのカスタム規則のみ表示します。ネットワーク通信は再現せず、既定の規則や有効な規則は表示しません。')}</p>
    <DirectionRules title={t('Inbound security rules', '受信セキュリティ規則')} rows={rules.Inbound} t={t}/>
    <DirectionRules title={t('Outbound security rules', '送信セキュリティ規則')} rows={rules.Outbound} t={t}/>
  </div>;
}
