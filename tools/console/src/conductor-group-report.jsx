import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';

export default function ConductorGroupReport({arn,queries,call,t}) {
  const [view,setView]=useState(null);
  const [rows,setRows]=useState([]);
  const [busy,setBusy]=useState(false);
  const [error,setError]=useState('');
  const revision=useRef(0);
  useEffect(()=>()=>{revision.current++},[]);
  async function load(accounts){
    const current=++revision.current;
    setBusy(true);
    setView(null);
    setRows([]);
    setError('');
    try {
      const result=accounts
        ? await call(queries.ListAccountAssociations,{Filters:{Association:arn}})
        : await call(queries.GetBillingGroupCostReport,{Arn:arn,GroupBy:['PRODUCT_NAME','BILLING_PERIOD']});
      if(current!==revision.current)return;
      const values=accounts?result.LinkedAccounts:result.BillingGroupCostReportResults;
      if(!Array.isArray(values))throw new Error(result.Message||result.message||t('Unable to load billing group data.','請求グループのデータを取得できません。'));
      setRows(values);
      setView(accounts?'accounts':'report');
    }catch(e){
      if(current===revision.current)setError(e.message);
    }finally{
      if(current===revision.current)setBusy(false);
    }
  }
  const attr=(row,key)=>row.Attributes?.find(field=>field.Key===key)?.Value;
  const columns=view==='accounts'?
    [{id:'account',header:t('Account ID','アカウント ID'),cell:row=>row.AccountId,isRowHeader:true},
     {id:'name',header:t('Account name','アカウント名'),cell:row=>row.AccountName}]:
    [{id:'product',header:t('Product','製品'),cell:row=>attr(row,'PRODUCT_NAME'),isRowHeader:true},
     {id:'period',header:t('Billing period','請求期間'),cell:row=>attr(row,'BILLING_PERIOD')},
     {id:'base',header:t('Measured cost (USD)','測定費用 (USD)'),cell:row=>row.AWSCost},
     {id:'proforma',header:t('Pro forma cost (USD)','見積費用 (USD)'),cell:row=>row.ProformaCost},
     {id:'margin',header:t('Margin (USD)','差額 (USD)'),cell:row=>row.Margin}];
  return <Container header={<Header variant="h2">{t('Group billing','グループ請求')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="xs">
        <Button disabled={busy} onClick={()=>load(true)}>{t('View linked accounts','リンクされたアカウントを表示')}</Button>
        <Button disabled={busy} onClick={()=>load(false)}>{t('View cost report','費用レポートを表示')}</Button>
      </SpaceBetween>
      {error&&<Alert type="error">{error}</Alert>}
      {view&&<Table items={rows} columnDefinitions={columns}
        empty={view==='accounts'?t('No linked accounts','リンクされたアカウントはありません'):t('No eligible charges for this billing month','この請求月の対象費用はありません')}/>}
    </SpaceBetween>
  </Container>;
}
