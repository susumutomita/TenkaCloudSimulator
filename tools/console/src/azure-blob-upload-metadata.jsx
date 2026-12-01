import React, {useRef} from 'react';
import {useLocale} from './i18n.jsx';
import {blobMetadataMaxFields} from './azure-blob-upload-metadata.mjs';
import './azure-blob-upload-metadata.css';

const errors = {
  name: ['Names must start with a letter or underscore and contain up to 128 ASCII letters, digits or underscores.', '名前は英字かアンダースコアで始め、半角英数字とアンダースコアで128文字まで入力してください。'],
  duplicate: ['This metadata name is already used. Names are not case-sensitive.', '同じ名前のメタデータがあります。大文字と小文字は区別されません。'],
  characters: ['Values must use printable ASCII.', '値には印刷可能な ASCII 文字のみを使用してください。'],
  spacing: ['Values cannot start or end with a space.', '値の先頭と末尾にスペースは使用できません。'],
  size: ['Metadata is limited to 32 fields and 8 KiB when stored.', 'メタデータは32項目、保存時に8 KiBまでです。'],
};

export default function BlobUploadMetadata({rows, setRows, error, disabled}) {
  const {t} = useLocale();
  const nextId = useRef(0);
  const add = () => {
    const id = nextId.current++;
    setRows(old => old.length < blobMetadataMaxFields ? [...old, {id, name: '', value: ''}] : old);
  };
  const update = (id, field, value) => setRows(old => old.map(row => row.id === id ? {...row, [field]: value} : row));
  return <>
    <details className="azure-blob-metadata">
      <summary>{t('Metadata (optional)', 'メタデータ（任意）')}</summary>
      <p>{t('Set name and value pairs for this upload. Replacing a blob does not keep its old metadata.',
        'このアップロードに名前と値の組を追加します。BLOB を置き換えると以前のメタデータは残りません。')}</p>
      <fieldset disabled={disabled}>
        <legend className="azure-visually-hidden">{t('Blob metadata fields', 'BLOB のメタデータ項目')}</legend>
        {rows.map(({id, name, value}, index) => <div key={id} className="azure-blob-metadata-row">
          <label>{t('Name', '名前')}<input type="text" value={name} maxLength={129} autoComplete="off"
            aria-label={t('Metadata name ', 'メタデータ名 ') + (index + 1)} onChange={event=>update(id, 'name', event.target.value)}/></label>
          <label>{t('Value', '値')}<input type="text" value={value} maxLength={8193} autoComplete="off"
            aria-label={t('Metadata value ', 'メタデータの値 ') + (index + 1)} onChange={event=>update(id, 'value', event.target.value)}/></label>
          <button type="button" aria-label={t('Remove metadata field ', 'メタデータ項目を削除 ') + (index + 1)}
            onClick={()=>setRows(old=>old.filter(row=>row.id !== id))}>{t('Remove', '削除')}</button>
        </div>)}
        <button type="button" disabled={rows.length >= blobMetadataMaxFields} onClick={add}>{t('Add metadata', 'メタデータを追加')}</button>
      </fieldset>
    </details>
    {error && <p className="azure-message azure-error" role="alert">{t(...errors[error])}</p>}
  </>;
}
