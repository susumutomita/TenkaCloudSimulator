import React, {useId} from 'react';
import {useLocale} from './i18n.jsx';
import {savedServiceBusQueueDelivery} from './azure-arm-servicebus-queue-settings.mjs';

const fields = [
  ['maxDeliveryCount', 'Maximum delivery count', '最大配信数'],
  ['lockDuration', 'Message lock duration', 'メッセージのロック期間'],
  ['defaultMessageTimeToLive', 'Default message time to live', '既定のメッセージ有効期間'],
  ['requiresSession', 'Sessions required', 'セッションの必須化'],
  ['deadLetteringOnMessageExpiration', 'Dead-lettering on message expiration', '有効期限切れメッセージの配信不能キューへの移動'],
  ['forwardTo', 'Forward to', '転送先'],
  ['forwardDeadLetteredMessagesTo', 'Forward dead-lettered messages to', '配信不能メッセージの転送先'],
];

function display(value, t) {
  if (value === undefined) return t('Not set','未設定');
  if (value === '') return t('Empty','空文字');
  if (typeof value === 'boolean') return value ? t('Enabled','有効') : t('Disabled','無効');
  return value;
}

export default function AzureServiceBusQueueSettings({detail}) {
  const {t} = useLocale();
  const id = useId();
  const settings = savedServiceBusQueueDelivery(detail);
  return <section aria-labelledby={id}>
    <h3 id={id}>{t('Delivery settings','配信設定')}</h3>
    {settings === null ? <p className="azure-message azure-error" role="alert">
      {t('The saved delivery settings could not be read from this response.','この応答から保存済みの配信設定を読み取れませんでした。')}
    </p> : <>
      <p>{t('Saved settings only. Messages have their own API. Sessions and forwarding are not simulated.',
        '保存済みの設定のみを表示します。メッセージは専用の API で扱います。セッションと転送は再現しません。')}</p>
      <dl>{fields.map(([field,en,ja]) => <React.Fragment key={field}>
        <dt>{t(en,ja)}</dt><dd>{display(settings[field],t)}</dd>
      </React.Fragment>)}</dl>
    </>}
  </section>;
}
