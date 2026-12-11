import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {editions, fetchPage, instanceTypes, networkBody, nextPage, nodeBody, send} from './managedblockchain-fabric.mjs';

const blank = {name: '', version: '2.2', edition: 'STARTER', member: '', username: 'admin', password: ''};
const token = () => crypto.randomUUID();

export default function ManagedBlockchainFabric({region, request, onPending}) {
  const {t} = useLocale();
  const [form, setForm] = useState(blank);
  const [networks, setNetworks] = useState([]);
  const [tokens, setTokens] = useState(['']);
  const [page, setPage] = useState(0);
  const [next, setNext] = useState('');
  const [chosen, setChosen] = useState(null);
  const [members, setMembers] = useState([]);
  const [nodes, setNodes] = useState([]);
  const [type, setType] = useState('');
  const [edition, setEdition] = useState('STARTER');
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  // One piece of work runs at a time. Only the member and node load of a chosen
  // network is replaceable: choosing another network aborts it and loads that one.
  const run = useCallback(async (work, done, replaceable = false) => {
    if (active.current) {
      if (!replaceable || !active.current.replaceable) return;
      active.current.abort();
    }
    const controller = new AbortController();
    controller.replaceable = replaceable;
    active.current = controller; setBusy(true); onPending(true); setFeedback(null);
    try {
      await work(controller.signal);
      if (active.current === controller && done) setFeedback({type: 'success', message: done});
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }, [onPending]);
  const base = '/networks';
  async function loadNetworks(index, tokenList, signal) {
    const result = await fetchPage(request, region, base, 'Networks', tokenList[index], {}, signal);
    setNetworks(result.items); setPage(index); setNext(result.next); setTokens(nextPage(tokenList, index, result.next));
  }
  async function loadChildren(network, signal) {
    // Follow every NextToken so the lists show everything the API lists.
    const collect = async (path, member, extra) => {
      const all = []; let cursor = '';
      do {
        const result = await fetchPage(request, region, path, member, cursor, extra, signal);
        all.push(...result.items); cursor = result.next;
      } while (cursor);
      return all;
    };
    // An aborted load was replaced by another network's: it publishes nothing.
    const detail = await send(request, region, base + '/' + network, 'GET', undefined, signal);
    if (signal.aborted) return;
    setEdition(detail.Network?.FrameworkAttributes?.Fabric?.Edition || 'STARTER'); setType('');
    const found = await collect(base + '/' + network + '/members', 'Members', {});
    if (signal.aborted) return;
    setMembers(found);
    const list = found[0] ? await collect(base + '/' + network + '/nodes', 'Nodes', {memberId: found[0].Id}) : [];
    if (!signal.aborted) setNodes(list);
  }
  useEffect(() => {run(signal => loadNetworks(0, [''], signal)); return () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}};}, []);
  const member = members[0];
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Hyperledger Fabric control plane only. No ledger or peer runs, so no transaction exists.', 'Hyperledger Fabric のコントロールプレーンのみです。台帳やピアは動作せず、トランザクションは存在しません。')}>{t('Fabric networks', 'Fabric ネットワーク')}</Header>}>
      <SpaceBetween size="m">
        <Table items={networks} trackBy="Id" selectionType="single" selectedItems={networks.filter(n => n.Id === chosen)}
          onSelectionChange={({detail}) => {
            // A write or a page load in flight keeps the current choice until it ends.
            if (active.current && !active.current.replaceable) return;
            const id = detail.selectedItems[0]?.Id || null; setChosen(id); setMembers([]); setNodes([]);
            if (id) run(signal => loadChildren(id, signal), undefined, true);
            else if (active.current) {active.current.abort(); active.current = null; setBusy(false); onPending(false);}
          }}
          loading={busy && !networks.length} loadingText={t('Loading', '読み込み中')}
          empty={<Box textAlign="center">{t('No networks', 'ネットワークがありません')}</Box>}
          header={<Header counter={'(' + networks.length + (next ? '+' : '') + ')'}>{t('Networks', 'ネットワーク')}</Header>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: n => n.Name},
            {id: 'id', header: t('ID', 'ID'), minWidth: 240, cell: n => n.Id},
            {id: 'version', header: t('Version', 'バージョン'), minWidth: 90, cell: n => n.FrameworkVersion},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: n => n.Status}]}/>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || page === 0} onClick={() => run(signal => loadNetworks(page - 1, tokens, signal))}>{t('Previous page', '前のページ')}</Button>
          <Button disabled={busy || !next} onClick={() => run(signal => loadNetworks(page + 1, tokens, signal))}>{t('Next page', '次のページ')}</Button>
          <Button disabled={busy} onClick={() => run(signal => loadNetworks(page, tokens, signal))}>{t('Refresh', '更新')}</Button>
        </SpaceBetween>
        {chosen && <SpaceBetween size="s">
          <Header variant="h3">{t('Member and nodes of ', 'メンバーとノード: ') + chosen}</Header>
          {member ? <Box>{member.Name} ({member.Id}) {member.Status}</Box> : <Box>{t('No member', 'メンバーがありません')}</Box>}
          <Table items={nodes} trackBy="Id" columnDefinitions={[
            {id: 'id', header: t('Node ID', 'ノード ID'), minWidth: 240, cell: n => n.Id},
            {id: 'type', header: t('Instance type', 'インスタンスタイプ'), minWidth: 140, cell: n => n.InstanceType},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: n => n.Status},
            {id: 'delete', header: '', minWidth: 120, cell: n => <Button disabled={busy} onClick={() =>
              run(async signal => {await send(request, region, base + '/' + chosen + '/nodes/' + n.Id + '?memberId=' + member.Id, 'DELETE', undefined, signal); await loadChildren(chosen, signal);}, t('Node deleted', 'ノードを削除しました'))}>{t('Delete', '削除')}</Button>}]}
            empty={<Box textAlign="center">{t('No nodes', 'ノードがありません')}</Box>}/>
          {member && <SpaceBetween direction="horizontal" size="s">
            <Select selectedOption={type ? {value: type, label: type} : null} placeholder={t('Instance type', 'インスタンスタイプ')} disabled={busy}
              options={(instanceTypes[edition] || instanceTypes.STARTER).map(v => ({value: v, label: v}))}
              onChange={({detail}) => setType(detail.selectedOption.value)}/>
            <Button disabled={busy || !type} onClick={() => run(async signal => {await send(request, region, base + '/' + chosen + '/nodes', 'POST', nodeBody({token: token(), member: member.Id, instanceType: type}), signal); await loadChildren(chosen, signal);}, t('Node created', 'ノードを作成しました'))}>{t('Create node', 'ノードを作成')}</Button>
            <Button disabled={busy} onClick={() => run(async signal => {await send(request, region, base + '/' + chosen + '/members/' + member.Id, 'DELETE', undefined, signal); setChosen(null); setMembers([]); setNodes([]); await loadNetworks(0, [''], signal);}, t('Member and network deleted', 'メンバーとネットワークを削除しました'))}>{t('Delete member and network', 'メンバーとネットワークを削除')}</Button>
          </SpaceBetween>}
        </SpaceBetween>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2">{t('Create Fabric network', 'Fabric ネットワークを作成')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Network name', 'ネットワーク名')}><Input value={form.name} disabled={busy} onChange={({detail}) => setForm(f => ({...f, name: detail.value}))}/></FormField>
        <FormField label={t('Edition', 'エディション')}><Select selectedOption={{value: form.edition, label: form.edition}} disabled={busy}
          options={editions.map(v => ({value: v, label: v}))} onChange={({detail}) => setForm(f => ({...f, edition: detail.selectedOption.value}))}/></FormField>
        <FormField label={t('Framework version', 'フレームワークバージョン')}><Select selectedOption={{value: form.version, label: form.version}} disabled={busy}
          options={['2.2'].map(v => ({value: v, label: v}))} onChange={({detail}) => setForm(f => ({...f, version: detail.selectedOption.value}))}/></FormField>
        <FormField label={t('First member name', '最初のメンバー名')}><Input value={form.member} disabled={busy} onChange={({detail}) => setForm(f => ({...f, member: detail.value}))}/></FormField>
        <FormField label={t('Administrator user name', '管理者ユーザー名')}><Input value={form.username} disabled={busy} onChange={({detail}) => setForm(f => ({...f, username: detail.value}))}/></FormField>
        <FormField label={t('Administrator password', '管理者パスワード')} constraintText={t('Validated and never stored.', '検証のみで保存されません。')}><Input type="password" value={form.password} disabled={busy} onChange={({detail}) => setForm(f => ({...f, password: detail.value}))}/></FormField>
        <Button variant="primary" disabled={busy || !form.name.trim() || !form.member.trim() || !form.username || !form.password}
          onClick={() => run(async signal => {await send(request, region, base, 'POST', networkBody({...form, token: token()}), signal); setForm(blank); await loadNetworks(0, [''], signal);}, t('Network created', 'ネットワークを作成しました'))}>{t('Create network', 'ネットワークを作成')}</Button>
      </SpaceBetween>
    </Container>
    {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
  </SpaceBetween>;
}
