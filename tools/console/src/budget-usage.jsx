import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';

export default function BudgetUsage({detail, operations, call, request, write, observed, busy, t}) {
  const name = detail.BudgetName;
  const live = useRef(false), sequence = useRef(0), intent = useRef(false);
  const [rows, setRows] = useState(null), [error, setError] = useState('');
  const [threshold, setThreshold] = useState(''), [recipient, setRecipient] = useState('');
  const [comparison, setComparison] = useState('GREATER_THAN'), [thresholdType, setThresholdType] = useState('ABSOLUTE_VALUE');
  const [execution, setExecution] = useState(''), [policy, setPolicy] = useState(''), [target, setTarget] = useState('');
  const [history, setHistory] = useState(null), [removal, setRemoval] = useState(null);
  const select = (value, options, change) => <Select selectedOption={options.find(o=>o.value===value)} options={options}
    disabled={busy} onChange={e=>change(e.detail.selectedOption.value)}/>;
  const subscriber = {SubscriptionType:'EMAIL', Address:recipient.trim()};
  const amount = Number(threshold);
  const valid = threshold.trim()!=='' && Number.isFinite(amount) && amount>=0 && !!subscriber.Address;
  async function load() {
    const id = ++sequence.current;
    try {
      const input = {BudgetName:name};
      const results = await Promise.allSettled([
        call(operations.read, input), call(operations.DescribeNotificationsForBudget, input),
        call(operations.DescribeBudgetActionsForBudget, input),
        request('/_simulator/v1/budgets/notifications?budget='+encodeURIComponent(name)).then(async r=>{
          if(!r.ok)throw Error(t('Could not read local notifications.', 'ローカル通知を取得できません。')+' ('+r.status+')');
          return r.json();
        }),
      ]);
      if (!live.current || sequence.current!==id) return;
      if(results[0].status==='rejected')throw results[0].reason;
      const out=results.map(r=>r.status==='fulfilled'?r.value:{});
      if (out[0].Budget?.BudgetName!==name) throw Error(t('The budget changed. Reopen it.', '予算が変わりました。開き直してください。'));
      observed(out[0].Budget);
      setRows({thresholds:out[1].Notifications||[], actions:out[2].Actions||[], notices:out[3].notifications||[]});
      setError(results.filter(r=>r.status==='rejected').map(r=>r.reason.message).join(' '));
    } catch(err){if(live.current&&sequence.current===id){setRows(null);setError(err.message)}}
  }
  useEffect(()=>{live.current=true;load();return()=>{live.current=false;++sequence.current}},[name]);
  async function change(op,input){
    if(intent.current||busy)return;
    const finish=write(); if(!finish)return;
    intent.current=true;setError('');setHistory(null);
    try{await call(op,input);if(live.current)await load()}
    catch(err){if(live.current)setError(err.message)}
    finally{intent.current=false;finish()}
  }
  function evaluate(){
    const input={};
    for(const key of ['BudgetName','BudgetType','TimeUnit','BudgetLimit','TimePeriod','CostFilters'])if(detail[key]!==undefined)input[key]=detail[key];
    return change(operations.update,{NewBudget:input});
  }
  const rule={NotificationType:'ACTUAL',ComparisonOperator:comparison,ThresholdType:thresholdType,Threshold:amount};
  function createNotice(e){e.preventDefault();if(valid)change(operations.CreateNotification,{BudgetName:name,Notification:rule,Subscribers:[subscriber]})}
  function createAction(){
    if(!valid||!execution.trim()||!target.trim()||!policy.trim())return;
    change(operations.CreateBudgetAction,{BudgetName:name,NotificationType:'ACTUAL',ActionType:'APPLY_IAM_POLICY',
      ActionThreshold:{ActionThresholdType:thresholdType,ActionThresholdValue:amount},
      ApprovalModel:'MANUAL',ExecutionRoleArn:execution.trim(),Definition:{IamActionDefinition:{Roles:[target.trim()],PolicyArn:policy.trim()}},Subscribers:[subscriber]});
  }
  async function inspect(id){
    const current=++sequence.current;
    try{const out=await call(operations.DescribeBudgetActionHistories,{BudgetName:name,ActionId:id});if(live.current&&current===sequence.current)setHistory(out.ActionHistories||[])}
    catch(err){if(live.current&&current===sequence.current)setError(err.message)}
  }
  const options=[[ 'GREATER_THAN',t('Greater than','より大きい')],['EQUAL_TO',t('Equal to','等しい')],['LESS_THAN',t('Less than','より小さい')]].map(([value,label])=>({value,label}));
  const units=[{value:'ABSOLUTE_VALUE',label:t('Bytes','バイト')},{value:'PERCENTAGE',label:t('Percent of budget','予算に対するパーセント')}];
  return <SpaceBetween size="l">
    {error&&<Alert type="error">{error}</Alert>}
    <Container header={<Header variant="h2" actions={<Button disabled={busy} onClick={evaluate}>{t('Evaluate usage','使用量を評価')}</Button>}>
      {t('Measured S3 storage','S3 ストレージ実測値')}</Header>}>
      <Box>{detail.CalculatedSpend?.ActualSpend?.Amount??'—'} {t('bytes','バイト')}</Box>
    </Container>
    <Container header={<Header variant="h2">{t('Actual usage threshold','実使用量のしきい値')}</Header>}>
      <form onSubmit={createNotice}><SpaceBetween size="m">
        <FormField label={t('Threshold unit','しきい値の単位')}>{select(thresholdType,units,setThresholdType)}</FormField>
        <FormField label={t('Threshold value','しきい値の値')}><Input type="number" value={threshold} disabled={busy} onChange={e=>setThreshold(e.detail.value)}/></FormField>
        <FormField label={t('Comparison','比較')}>{select(comparison,options,setComparison)}</FormField>
        <FormField label={t('Local recipient (.test email)','ローカル受信者（.test メールアドレス）')}><Input type="email" value={recipient} disabled={busy} onChange={e=>setRecipient(e.detail.value)}/></FormField>
        <Button formAction="submit" disabled={busy||!valid}>{t('Add notification','通知を追加')}</Button>
      </SpaceBetween></form>
    </Container>
    <Table items={rows?.thresholds||[]} loading={!rows&&!error} header={<Header variant="h2">{t('Notification thresholds','通知しきい値')}</Header>}
      empty={<Box>{t('No notification thresholds','通知しきい値はありません')}</Box>}
      columnDefinitions={[
        {id:'threshold',header:t('Threshold','しきい値'),cell:r=>r.ComparisonOperator+' '+r.Threshold+' '+r.ThresholdType},
        {id:'state',header:t('State','状態'),cell:r=>r.NotificationState},
        {id:'remove',header:t('Actions','操作'),cell:r=><Button disabled={busy} onClick={()=>setRemoval({label:t('Remove threshold','しきい値を削除'),op:operations.DeleteNotification,input:{BudgetName:name,Notification:r}})}>{t('Remove threshold','しきい値を削除')}</Button>},
      ]}/>
    <Table items={rows?.notices||[]} loading={!rows&&!error} trackBy="id" header={<Header variant="h2">{t('Local notifications','ローカル通知')}</Header>}
      empty={<Box>{t('No local notifications','ローカル通知はありません')}</Box>}
      columnDefinitions={[
        {id:'time',header:t('Recorded at','記録日時'),cell:r=>r.at},
        {id:'observed',header:t('Bytes','バイト'),cell:r=>r.bytes},
        {id:'recipient',header:t('Recipients','受信者'),cell:r=>r.recipients.join(', ')},
      ]}/>
    <Container header={<Header variant="h2" description={t('The proposal becomes pending when actual usage exceeds the selected threshold. The simulator records the recipient for local review.', '実際の使用量が指定したしきい値を超えると、提案は承認待ちになります。受信者はローカルでの確認用に記録します。')}>{t('Budget action proposal','予算アクションの提案')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Execution role ARN','実行ロール ARN')}><Input value={execution} disabled={busy} onChange={e=>setExecution(e.detail.value)}/></FormField>
        <FormField label={t('Target role name','対象ロール名')}><Input value={target} disabled={busy} onChange={e=>setTarget(e.detail.value)}/></FormField>
        <FormField label={t('Customer-managed policy ARN','カスタマー管理ポリシー ARN')}><Input value={policy} disabled={busy} onChange={e=>setPolicy(e.detail.value)}/></FormField>
        <Button disabled={busy||!valid||!target.trim()||!execution.trim()||!policy.trim()} onClick={createAction}>{t('Create proposal','提案を作成')}</Button>
      </SpaceBetween>
    </Container>
    <Table items={rows?.actions||[]} loading={!rows&&!error} trackBy="ActionId" header={<Header variant="h2">{t('Budget actions','予算アクション')}</Header>}
      empty={<Box>{t('No budget actions','予算アクションはありません')}</Box>}
      columnDefinitions={[
        {id:'id',header:t('Action ID','アクション ID'),cell:a=><span className="catalog-key">{a.ActionId}</span>},
        {id:'state',header:t('Status','状態'),cell:a=>a.Status},
        {id:'history',header:t('Actions','操作'),cell:a=><SpaceBetween direction="horizontal" size="xs"><Button disabled={busy} onClick={()=>inspect(a.ActionId)}>{t('View history','履歴を表示')}</Button>
          <Button disabled={busy} onClick={()=>setRemoval({label:t('Remove proposal','提案を削除'),op:operations.DeleteBudgetAction,input:{BudgetName:name,ActionId:a.ActionId}})}>{t('Remove proposal','提案を削除')}</Button></SpaceBetween>},
      ]}/>
    {history&&<Table items={history} header={<Header variant="h2">{t('Action history','アクション履歴')}</Header>}
      columnDefinitions={[{id:'event',header:t('Event','イベント'),cell:v=>v.EventType},{id:'state',header:t('Status','状態'),cell:v=>v.Status},
        {id:'detail',header:t('Details','詳細'),cell:v=>v.ActionHistoryDetails?.Message}]}/>}
    <Modal visible={!!removal} header={removal?.label||''} closeAriaLabel={t('Dismiss','閉じる')} onDismiss={()=>setRemoval(null)}
      footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs">
        <Button variant="link" onClick={()=>setRemoval(null)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" disabled={busy} onClick={()=>{const item=removal;setRemoval(null);if(item)change(item.op,item.input)}}>{removal?.label}</Button>
      </SpaceBetween></Box>}>
      {t('Remove this configuration from the budget?', 'この設定を予算から削除しますか？')}
    </Modal>
  </SpaceBetween>;
}
