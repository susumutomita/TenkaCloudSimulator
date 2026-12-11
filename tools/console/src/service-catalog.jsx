import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {afterPage, call, firstPager, grantBody, hasNext, listOutcome, loadLists, move, pageInput, productRow, provisionBody, provisionedRow, recordSummary, terminateBody} from './service-catalog.mjs';

// Products (SearchProductsAsAdmin), versions (ListProvisioningArtifacts) and
// provisioned products (ScanProvisionedProducts at Account level) read from
// the native API, which the generic catalog table does not list because these
// operations are bound to native handlers.
export default function ServiceCatalog({region, request}) {
  const {t} = useLocale();
  const [products, setProducts] = useState([]);
  const [productPager, setProductPager] = useState(firstPager());
  const [provisioned, setProvisioned] = useState([]);
  const [ppPager, setPPPager] = useState(firstPager());
  const [versions, setVersions] = useState([]);
  const [form, setForm] = useState({product: '', version: '', name: '', parameters: '', path: ''});
  const [grant, setGrant] = useState({portfolio: '', principal: ''});
  const [chosen, setChosen] = useState([]);
  const [record, setRecord] = useState(null);
  const [feedback, setFeedback] = useState(null);
  // Each table keeps the error of its own last load.
  const [listErrors, setListErrors] = useState({});
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);

  // run performs one request at a time. With a list name, its error belongs
  // to that table; otherwise to the panel's feedback.
  async function run(work, list) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true);
    if (list) setListErrors(errors => listOutcome(errors, list, null)); else setFeedback(null);
    try {
      await work(controller.signal, () => active.current === controller);
    } catch (error) {
      if (active.current !== controller) return;
      if (list) setListErrors(errors => listOutcome(errors, list, error)); else setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); }
    }
  }
  const loadProducts = (pager, signal) => call(request, region, 'SearchProductsAsAdmin', pageInput(pager, {PageSize: 20}), signal).then(out => {
    setProducts((out.ProductViewDetails || []).map(productRow)); setProductPager(afterPage(pager, out.NextPageToken));
  });
  const loadProvisioned = (pager, signal) => call(request, region, 'ScanProvisionedProducts', pageInput(pager, {PageSize: 20, AccessLevelFilter: {Key: 'Account', Value: 'self'}}), signal).then(out => {
    setProvisioned((out.ProvisionedProducts || []).map(provisionedRow)); setPPPager(afterPage(pager, out.NextPageToken)); setChosen([]);
  });
  useEffect(() => { run(async (signal, current) => {
    const errors = await loadLists({products: () => loadProducts(firstPager(), signal), provisioned: () => loadProvisioned(firstPager(), signal)});
    if (current()) setListErrors(errors);
  }); }, [region]);

  const pickProduct = product => run(async signal => {
    const out = await call(request, region, 'ListProvisioningArtifacts', {ProductId: product}, signal);
    setVersions((out.ProvisioningArtifactDetails || []).filter(v => v.Active && v.Guidance !== 'DEPRECATED'));
    setForm(current => ({...current, product, version: ''}));
  });
  const provision = () => {
    const parsed = provisionBody(form);
    if (parsed.error) { setFeedback({type: 'error', message: t(parsed.error, parsed.error)}); return; }
    run(async signal => {
      const out = await call(request, region, 'ProvisionProduct', parsed.body, signal);
      setRecord(recordSummary(out.RecordDetail));
      await loadProvisioned(firstPager(), signal);
    });
  };
  const terminate = () => run(async signal => {
    const out = await call(request, region, 'TerminateProvisionedProduct', terminateBody(chosen[0].id), signal);
    setRecord(recordSummary(out.RecordDetail));
    await loadProvisioned(firstPager(), signal);
  });
  const share = () => {
    const parsed = grantBody(grant.portfolio, grant.principal);
    if (parsed.error) { setFeedback({type: 'error', message: t(parsed.error, parsed.error)}); return; }
    run(async signal => {
      await call(request, region, 'AssociatePrincipalWithPortfolio', parsed.body, signal);
      if (form.product) await call(request, region, 'AssociateProductWithPortfolio', {PortfolioId: parsed.body.PortfolioId, ProductId: form.product}, signal);
      setFeedback({type: 'success', message: t('Access granted', 'アクセスを付与しました')});
    });
  };
  const productOptions = products.map(p => ({value: p.id, label: p.name || p.id, description: p.id}));
  const versionOptions = versions.map(v => ({value: v.Id, label: v.Name || v.Id, description: v.Id}));
  const pagerButtons = (pager, load, list) => <SpaceBetween direction="horizontal" size="xs">
    <Button disabled={busy || pager.index === 0} onClick={() => run(signal => load(move(pager, -1), signal), list)}>{t('Previous', '前へ')}</Button>
    <Button disabled={busy || !hasNext(pager)} onClick={() => run(signal => load(move(pager, 1), signal), list)}>{t('Next', '次へ')}</Button>
  </SpaceBetween>;
  return <Container header={<Header variant="h2" description={t('Products launch as stacks of the local CloudFormation engine with your own permissions.', 'プロダクトは、あなた自身の権限でローカル CloudFormation のスタックとして起動されます。')}>{t('Products and provisioned products', 'プロダクトとプロビジョニング済みプロダクト')}</Header>}>
    <SpaceBetween size="m">
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      {listErrors.products && <Alert type="error">{listErrors.products}</Alert>}
      <Table variant="embedded" items={products} trackBy="id" header={<Header counter={'(' + products.length + (hasNext(productPager) ? '+' : '') + ')'} actions={pagerButtons(productPager, loadProducts, 'products')}>{t('Products', 'プロダクト')}</Header>}
        empty={t('No products in this Region.', 'このリージョンにプロダクトはありません。')}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: r => r.name},
          {id: 'id', header: t('Product ID', 'プロダクト ID'), minWidth: 200, cell: r => <code>{r.id}</code>},
          {id: 'owner', header: t('Owner', '所有者'), minWidth: 120, cell: r => r.owner},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: r => r.created}]}/>
      <FormField label={t('Product', 'プロダクト')}><Select selectedOption={productOptions.find(o => o.value === form.product) || null} options={productOptions} disabled={busy}
        placeholder={t('Choose a product', 'プロダクトを選択')} onChange={({detail}) => pickProduct(detail.selectedOption.value)}/></FormField>
      <FormField label={t('Version', 'バージョン')} description={t('Inactive and deprecated versions cannot be launched.', '無効または非推奨のバージョンは起動できません。')}>
        <Select selectedOption={versionOptions.find(o => o.value === form.version) || null} options={versionOptions} disabled={busy || !form.product}
          placeholder={t('Choose a version', 'バージョンを選択')} onChange={({detail}) => setForm(c => ({...c, version: detail.selectedOption.value}))}/></FormField>
      <FormField label={t('Provisioned product name', 'プロビジョニング済みプロダクト名')}><Input value={form.name} disabled={busy} onChange={({detail}) => setForm(c => ({...c, name: detail.value}))}/></FormField>
      <FormField label={t('Launch path ID (optional)', '起動パス ID (任意)')}><Input value={form.path} disabled={busy} onChange={({detail}) => setForm(c => ({...c, path: detail.value}))}/></FormField>
      <FormField label={t('Parameters', 'パラメーター')} constraintText={t('One Key=Value per line', '1 行に 1 つの Key=Value')}><Textarea value={form.parameters} disabled={busy} onChange={({detail}) => setForm(c => ({...c, parameters: detail.value}))}/></FormField>
      <Button variant="primary" disabled={busy} onClick={provision}>{t('Provision product', 'プロダクトをプロビジョニング')}</Button>
      {record && <Alert type={record.status === 'SUCCEEDED' ? 'success' : 'error'} header={record.type + ' ' + record.status}>
        <code>{record.id}</code>{record.errors.map(e => <div key={e}>{e}</div>)}</Alert>}
      <SpaceBetween direction="horizontal" size="xs">
        <FormField label={t('Portfolio ID', 'ポートフォリオ ID')}><Input value={grant.portfolio} disabled={busy} onChange={({detail}) => setGrant(g => ({...g, portfolio: detail.value}))}/></FormField>
        <FormField label={t('IAM principal ARN', 'IAM プリンシパル ARN')} description={t('The selected product is added to the portfolio too.', '選択中のプロダクトもポートフォリオに追加します。')}>
          <Input value={grant.principal} disabled={busy} onChange={({detail}) => setGrant(g => ({...g, principal: detail.value}))}/></FormField>
      </SpaceBetween>
      <Button disabled={busy} onClick={share}>{t('Grant access', 'アクセスを付与')}</Button>
      {listErrors.provisioned && <Alert type="error">{listErrors.provisioned}</Alert>}
      <Table variant="embedded" items={provisioned} trackBy="id" selectionType="single" selectedItems={chosen} onSelectionChange={({detail}) => setChosen(detail.selectedItems)}
        ariaLabels={{selectionGroupLabel: t('Select', '選択'), itemSelectionLabel: (_, item) => item.name, allItemsSelectionLabel: () => t('Select all', 'すべて選択')}}
        header={<Header counter={'(' + provisioned.length + (hasNext(ppPager) ? '+' : '') + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
          {pagerButtons(ppPager, loadProvisioned, 'provisioned')}
          <Button disabled={busy || !chosen.length} onClick={terminate}>{t('Terminate', '終了')}</Button></SpaceBetween>}>{t('Provisioned products', 'プロビジョニング済みプロダクト')}</Header>}
        empty={t('No provisioned products in this Region.', 'このリージョンにプロビジョニング済みプロダクトはありません。')}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: r => r.name},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: r => r.status},
          {id: 'message', header: t('Message', 'メッセージ'), minWidth: 240, cell: r => r.message},
          {id: 'id', header: t('ID', 'ID'), minWidth: 180, cell: r => <code>{r.id}</code>},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: r => r.created}]}/>
    </SpaceBetween>
  </Container>;
}
