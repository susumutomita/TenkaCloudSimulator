import React,{useLayoutEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {renderSESTemplatePreview,sesPreviewFailure,sesPreviewSelection} from './ses-template-preview.mjs';

export default function SESTemplatePreview({request,scopeKey,disabled,...scope}) {
  const selection = sesPreviewSelection(scope);
  if (!selection || typeof request !== 'function') return null;
  return <Preview key={JSON.stringify([scopeKey,selection.region,selection.template])}
    request={request} selection={selection} disabled={disabled}/>;
}

function Preview({request,selection,disabled}) {
  const {t} = useLocale();
  const [data,setData] = useState('{}'), [result,setResult] = useState(null);
  const active = useRef(null);
  function retire() {
    const controller = active.current;
    active.current = null;
    controller?.abort();
  }
  useLayoutEffect(()=>()=>retire(),[]);
  function change(value) {
    retire();
    setData(value);
    setResult(null);
  }
  async function render(event) {
    event.preventDefault();
    if (disabled || active.current) return;
    const controller = new AbortController();
    active.current = controller;
    setResult({pending:true});
    try {
      const mime = await renderSESTemplatePreview({request,selection,data,signal:controller.signal});
      if (active.current === controller) setResult({mime});
    } catch (error) {
      if (active.current === controller) setResult({error:sesPreviewFailure(error)});
    } finally {
      if (active.current === controller) active.current = null;
    }
  }
  const errors = {
    'invalid-data':t('Enter a JSON object with string values.','値を文字列にした JSON オブジェクトを入力してください。'),
    'invalid-preview':t('Check that every simple template tag has a value and that the preview fits the size limit.','単純なテンプレートタグすべてに値があり、プレビューがサイズ制限内か確認してください。'),
    denied:t('This identity cannot preview the selected template.','現在の ID では、選択したテンプレートをプレビューできません。'),
    missing:t('The saved template no longer exists in this Region.','このリージョンには、保存されたテンプレートが見つかりません。'),
    busy:t('SES is busy. Try again when ready.','SES が混み合っています。時間をおいて再試行してください。'),
  };
  return <Container header={<Header variant="h2">{t('Template preview','テンプレートのプレビュー')}</Header>}>
    <form onSubmit={render}>
      <SpaceBetween size="s">
        <Box color="text-body-secondary">{t('Previews the saved template as raw MIME. No email is sent.','保存済みテンプレートを MIME の原文で確認します。メールは送信しません。')}</Box>
        <FormField label={t('Sample values (JSON)','サンプル値（JSON）')} controlId="ses-preview-values"
          description={t('Example: {"name":"Aki"}','例: {"name":"Aki"}')} errorText={result?.error==='invalid-data'?errors['invalid-data']:undefined}>
          <Textarea value={data} onChange={({detail})=>change(detail.value)} disabled={disabled} rows={3} spellcheck={false}/>
        </FormField>
        <Button variant="primary" formAction="submit" disabled={disabled} loading={!!result?.pending}>{t('Preview template','プレビュー')}</Button>
        {result?.error&&result.error!=='invalid-data'&&<Alert type="error" header={t('Preview unavailable','プレビューできませんでした')}>
          {errors[result.error]??t('The preview could not be read. No email was sent.','プレビューを取得できませんでした。メールは送信していません。')}
        </Alert>}
        {result?.mime&&<pre className="catalog-json" tabIndex={0} aria-label={t('Rendered MIME','レンダリングした MIME')}>{result.mime}</pre>}
      </SpaceBetween>
    </form>
  </Container>;
}
