import React, {useId} from 'react';
import {useLocale} from './i18n.jsx';
import {savedKeyVaultNetwork} from './azure-arm-key-vault-network.mjs';

const fields = [
  ['publicNetworkAccess', 'Public network access', 'パブリック ネットワーク アクセス'],
  ['defaultAction', 'Firewall default action', 'ファイアウォールの既定のアクション'],
  ['bypass', 'Firewall bypass', 'ファイアウォールのバイパス'],
];

function display(value, t) {
  if (value === undefined) return t('Not set', '未設定');
  if (value === '') return t('Empty', '空文字');
  return value;
}

export default function AzureKeyVaultNetwork({detail}) {
  const {t} = useLocale();
  const id = useId();
  const settings = savedKeyVaultNetwork(detail);
  return <section aria-labelledby={id}>
    <h3 id={id}>{t('Configured network settings', '構成済みのネットワーク設定')}</h3>
    {settings === null ? <p className="azure-message azure-error" role="alert">
      {t('The saved network settings could not be read from this response.', 'この応答から保存済みのネットワーク設定を読み取れませんでした。')}
    </p> : <>
      <p>{t('Saved settings only. This simulator does not evaluate network access.',
        '保存済みの設定のみを表示します。このシミュレーターはネットワーク アクセスを評価しません。')}</p>
      <dl>{fields.map(([field, en, ja]) => <React.Fragment key={field}>
        <dt>{t(en, ja)}</dt><dd>{display(settings[field], t)}</dd>
      </React.Fragment>)}</dl>
    </>}
  </section>;
}
