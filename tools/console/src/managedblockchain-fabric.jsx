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
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {collect, editions, fetchPage, instanceTypes, inviteActions, networkBody, nextPage, nodeBody, proposalBody, send, voteBody} from './managedblockchain-fabric.mjs';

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
  const [actor, setActor] = useState(null);
  const [proposals, setProposals] = useState([]);
  const [proposal, setProposal] = useState(null);
  const [detail, setDetail] = useState(null);
  const [votes, setVotes] = useState([]);
  const [accounts, setAccounts] = useState('');
  const [removal, setRemoval] = useState('');
  const shown = useRef({network: null, proposal: null});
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
  async function loadChildren(network, signal, preferred) {
    // Follow every NextToken so the lists show everything the API lists.
    // An aborted load was replaced by another network's: it publishes nothing,
    // and a result for a network that is no longer chosen is dropped too.
    const current = () => !signal.aborted && shown.current.network === network;
    const info = await send(request, region, base + '/' + network, 'GET', undefined, signal);
    if (!current()) return;
    setEdition(info.Network?.FrameworkAttributes?.Fabric?.Edition || 'STARTER'); setType('');
    const found = await collect(request, region, base + '/' + network + '/members', 'Members', {}, signal);
    if (!current()) return;
    const acting = found.find(m => m.Id === preferred) || found[0];
    setMembers(found); setActor(acting ? acting.Id : null);
    const list = acting ? await collect(request, region, base + '/' + network + '/nodes', 'Nodes', {memberId: acting.Id}, signal) : [];
    if (!current()) return;
    setNodes(list);
    const open = await collect(request, region, base + '/' + network + '/proposals', 'Proposals', {}, signal);
    if (current()) setProposals(open);
  }
  async function loadProposal(network, id, signal) {
    const current = () => !signal.aborted && shown.current.network === network && shown.current.proposal === id;
    const got = await send(request, region, base + '/' + network + '/proposals/' + id, 'GET', undefined, signal);
    if (!current()) return;
    const cast = await collect(request, region, base + '/' + network + '/proposals/' + id + '/votes', 'ProposalVotes', {}, signal);
    if (!current()) return;
    setDetail(got.Proposal || null); setVotes(cast);
  }
  function chooseProposal(id) {
    shown.current = {...shown.current, proposal: id}; setProposal(id); setDetail(null); setVotes([]);
  }
  useEffect(() => {run(signal => loadNetworks(0, [''], signal)); return () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}};}, []);
  const member = members.find(m => m.Id === actor);
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Hyperledger Fabric control plane only. No ledger or peer runs, so no transaction exists.', 'Hyperledger Fabric のコントロールプレーンのみです。台帳やピアは動作せず、トランザクションは存在しません。')}>{t('Fabric networks', 'Fabric ネットワーク')}</Header>}>
      <SpaceBetween size="m">
        <SelectableTable label={t('Networks', 'ネットワーク')} rowName={n => n.Name + ' ' + n.Id}
          items={networks} trackBy="Id" selectedItems={networks.filter(n => n.Id === chosen)}
          onSelectionChange={({detail}) => {
            // A write or a page load in flight keeps the current choice until it ends.
            if (active.current && !active.current.replaceable) return;
            const id = detail.selectedItems[0]?.Id || null; setChosen(id); setMembers([]); setNodes([]); setActor(null); setProposals([]);
            shown.current = {network: id, proposal: null}; chooseProposal(null); setRemoval('');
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
          <Header variant="h3">{t('Members and nodes of ', 'メンバーとノード: ') + chosen}</Header>
          {members.length ? members.map(m => <Box key={m.Id}>{m.Name} ({m.Id}) {m.Status}</Box>) : <Box>{t('No member', 'メンバーがありません')}</Box>}
          {members.length > 1 && <FormField label={t('Act as member', '操作するメンバー')}><Select selectedOption={member ? {value: member.Id, label: member.Name + ' (' + member.Id + ')'} : null} disabled={busy}
            options={members.map(m => ({value: m.Id, label: m.Name + ' (' + m.Id + ')'}))}
            onChange={({detail}) => {const id = detail.selectedOption.value; setActor(id); setNodes([]); run(signal => loadChildren(chosen, signal, id), undefined, true);}}/></FormField>}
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
            <Button disabled={busy} onClick={() => run(async signal => {
              await send(request, region, base + '/' + chosen + '/members/' + member.Id, 'DELETE', undefined, signal);
              if (members.length > 1) {await loadChildren(chosen, signal); return;}
              shown.current = {network: null, proposal: null}; setChosen(null); setMembers([]); setNodes([]); setProposals([]); chooseProposal(null); await loadNetworks(0, [''], signal);
            }, members.length > 1 ? t('Member deleted', 'メンバーを削除しました') : t('Last member and its network deleted', '最後のメンバーとネットワークを削除しました'))}>{members.length > 1 ? t('Delete member', 'メンバーを削除') : t('Delete last member and network', '最後のメンバーとネットワークを削除')}</Button>
          </SpaceBetween>}
          <Header variant="h3" description={t('Each member present when a proposal was created votes once; the network voting policy decides it.', '提案作成時のメンバーが一度ずつ投票し、ネットワークの投票ポリシーで決まります。')}>{t('Proposals', '提案')}</Header>
          <SelectableTable label={t('Proposals', '提案')} rowName={p => p.ProposalId}
            items={proposals} trackBy="ProposalId" selectedItems={proposals.filter(p => p.ProposalId === proposal)}
            onSelectionChange={({detail}) => {
              // A write in flight keeps the current proposal until it ends.
              if (active.current && !active.current.replaceable) return;
              const id = detail.selectedItems[0]?.ProposalId || null; chooseProposal(id);
              if (id) run(signal => loadProposal(chosen, id, signal), undefined, true);
            }}
            empty={<Box textAlign="center">{t('No proposals', '提案がありません')}</Box>}
            columnDefinitions={[
              {id: 'id', header: t('Proposal ID', '提案 ID'), minWidth: 240, cell: p => p.ProposalId},
              {id: 'by', header: t('Proposed by', '提案者'), minWidth: 140, cell: p => p.ProposedByMemberName},
              {id: 'status', header: t('Status', 'ステータス'), minWidth: 130, cell: p => p.Status},
              {id: 'expires', header: t('Expires', '期限'), minWidth: 200, cell: p => p.ExpirationDate}]}/>
          {detail && detail.ProposalId === proposal && <SpaceBetween size="xs">
            <Box>{t('Actions: ', 'アクション: ') + JSON.stringify(detail.Actions)}</Box>
            <Box>{'YES ' + detail.YesVoteCount + ' / NO ' + detail.NoVoteCount + ' / ' + t('outstanding ', '未投票 ') + detail.OutstandingVoteCount + ' (' + detail.Status + ')'}</Box>
            <Table items={votes} trackBy="MemberId" empty={<Box textAlign="center">{t('No votes', '投票がありません')}</Box>} columnDefinitions={[
              {id: 'member', header: t('Member', 'メンバー'), minWidth: 200, cell: v => v.MemberName + ' (' + v.MemberId + ')'},
              {id: 'vote', header: t('Vote', '投票'), minWidth: 80, cell: v => v.Vote}]}/>
            {member && detail.Status === 'IN_PROGRESS' && <SpaceBetween direction="horizontal" size="xs">
              {['YES', 'NO'].map(value => <Button key={value} disabled={busy} onClick={() => {
                const network = chosen, id = proposal, voter = member.Id;
                run(async signal => {await send(request, region, base + '/' + network + '/proposals/' + id + '/votes', 'POST', voteBody(voter, value), signal); await loadChildren(network, signal, voter); await loadProposal(network, id, signal);}, t('Vote recorded', '投票しました'));
              }}>{t('Vote ' + value + ' as ', value + ' に投票: ') + member.Name}</Button>)}
            </SpaceBetween>}
          </SpaceBetween>}
          {member && <SpaceBetween size="xs">
            <FormField label={t('Invite AWS account IDs', '招待する AWS アカウント ID')} constraintText={t('12-digit IDs, separated by commas. Only this account can accept in the simulator.', '12 桁の ID をカンマ区切りで入力します。シミュレーターで承諾できるのはこのアカウントだけです。')}>
              <Input value={accounts} disabled={busy} onChange={({detail}) => setAccounts(detail.value)}/></FormField>
            <SpaceBetween direction="horizontal" size="xs">
              <Button disabled={busy || !accounts.trim()} onClick={() => {
                const network = chosen, proposer = member.Id;
                run(async signal => {await send(request, region, base + '/' + network + '/proposals', 'POST', proposalBody({token: token(), member: proposer, actions: inviteActions(accounts)}), signal); setAccounts(''); await loadChildren(network, signal, proposer);}, t('Proposal created', '提案を作成しました'));
              }}>{t('Propose invitation', '招待を提案')}</Button>
              <Select selectedOption={removal ? {value: removal, label: removal} : null} placeholder={t('Member to remove', '削除するメンバー')} disabled={busy}
                options={members.map(m => ({value: m.Id, label: m.Id}))} onChange={({detail}) => setRemoval(detail.selectedOption.value)}/>
              <Button disabled={busy || !removal} onClick={() => {
                const network = chosen, proposer = member.Id, target = removal;
                run(async signal => {await send(request, region, base + '/' + network + '/proposals', 'POST', proposalBody({token: token(), member: proposer, actions: {Removals: [{MemberId: target}]}}), signal); setRemoval(''); await loadChildren(network, signal, proposer);}, t('Proposal created', '提案を作成しました'));
              }}>{t('Propose removal', '削除を提案')}</Button>
            </SpaceBetween>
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
