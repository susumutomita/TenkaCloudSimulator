import React,{useEffect,useLayoutEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';

function api(request,region,signal) {
  return async (path,method='GET',input) => {
    const headers={'X-Simulator-Service':'wellarchitected','X-Simulator-Region':region};
    if(input!==undefined)headers['Content-Type']='application/json';
    const response=await request(path,{method,headers,signal,...(input!==undefined&&{body:JSON.stringify(input)})});
    return response.status===204||response.headers.get('Content-Length')==='0'?{}:JSON.parse((await response.text())||'{}');
  };
}
function readPages(call,path,field,method='GET',inputs={}) {
  return (async () => {
    const results=[],tokens=new Set();
    let token='';
    do {
      const input={...inputs,MaxResults:50,...(token&&{NextToken:token})};
      const page=method==='GET'?await call(path+'?'+new URLSearchParams(input)):await call(path,method,input);
      if(!Array.isArray(page[field])||tokens.has(page.NextToken)||results.length>250)throw Error('Unexpected Well-Architected page.');
      results.push(...page[field]);token=page.NextToken||'';
      if(token)tokens.add(token);
    } while(token);
    return results;
  })();
}
function useAction(request,region,lock) {
  const active=useRef(null),mounted=useRef(true);
  const [state,setState]=useState({busy:false,error:''});
  useLayoutEffect(()=>{mounted.current=true;return ()=>{mounted.current=false;active.current?.controller.abort()}},[]);
  async function run(write,task,accept,clear) {
    if(active.current?.write)return;
    active.current?.controller.abort();
    const release=write?lock():null;
    if(write&&!release)return;
    const owner={controller:new AbortController(),write};
    active.current=owner;setState({busy:true,error:''});
    try {
      const result=await task(api(request,region,owner.controller.signal));
      if(mounted.current&&active.current===owner){accept(result);setState({busy:false,error:''})}
    } catch(error) {
      if(mounted.current&&active.current===owner){clear?.();setState({busy:false,error:error.message})}
    } finally {
      if(active.current===owner)active.current=null;
      release?.();
    }
  }
  return {...state,run};
}
function Pick({label,value,values,change,disabled}) {
  return <FormField label={label}><Select ariaLabel={label} disabled={disabled} selectedOption={values.find(o=>o.value===value)||null}
    options={values} onChange={e=>change(e.detail.selectedOption.value)}/></FormField>;
}
const lensOptions=rows=>rows.map(l=>({value:l.LensArn,label:l.LensName,description:l.LensVersion||l.LensArn}));
// Keep the same idempotency token if a native write or its readback was interrupted.
function useIntentToken() {
  const intent=useRef(null);
  return {
    get(...values) {
      const key=JSON.stringify(values);
      if(intent.current?.key!==key)intent.current={key,value:crypto.randomUUID()};
      return intent.current.value;
    },
    clear(){intent.current=null}
  };
}

export function LensLibrary({request,region,lock}) {
  const {t}=useLocale(),action=useAction(request,region,lock),intent=useIntentToken();
  const [rows,setRows]=useState([]),[selected,setSelected]=useState(''),[source,setSource]=useState(''),[version,setVersion]=useState('');
  const [confirm,setConfirm]=useState(false);
  const read=call=>readPages(call,'/lenses','LensSummaries','GET',{LensType:'CUSTOM_SELF'});
  function render(rows,wanted){setRows(rows);setSelected(rows.some(r=>r.LensArn===wanted)?wanted:rows[0]?.LensArn||'')}
  function refresh(){action.run(false,read,r=>render(r,selected),()=>{setRows([]);setSelected('')})}
  useEffect(refresh,[region]);
  const current=rows.find(r=>r.LensArn===selected);
  async function write(call,kind){
    let arn=selected;
    if(kind==='import'){
      const result=await call('/importLens','PUT',{JSONString:source,ClientRequestToken:intent.get(kind,source)});
      if(result.Status!=='COMPLETE'||!result.LensArn)throw Error('Missing import receipt.');
      arn=result.LensArn;
    } else if(kind==='publish'){
      const result=await call('/lenses/'+encodeURIComponent(arn)+'/versions','POST',{LensVersion:version,ClientRequestToken:intent.get(kind,arn,version)});
      if(result.LensArn!==arn||result.LensVersion!==version)throw Error('Unexpected version receipt.');
    } else {await call('/lenses/'+encodeURIComponent(arn)+'?'+new URLSearchParams({LensStatus:'ALL',ClientRequestToken:intent.get(kind,arn)}),'DELETE')}
    return {rows:await read(call),arn};
  }
  function submit(kind){setConfirm(false);action.run(true,c=>write(c,kind),({rows,arn})=>{intent.clear();render(rows,arn);if(kind==='import')setSource('');if(kind==='publish')setVersion('')})}
  return <Container header={<Header variant="h2" actions={<Button disabled={action.busy} onClick={refresh}>{t('Refresh lenses','レンズを更新')}</Button>}>{t('Custom lens library','カスタムレンズ')}</Header>}>
    <SpaceBetween size="m">
      {action.error&&<Alert type="error">{action.error}</Alert>}
      <FormField label={t('Custom lens JSON','カスタムレンズ JSON')} description={t('Use schema 2021-11-01 with ordered risk rules and text improvement plans.','2021-11-01 形式でリスクルールと改善計画のテキストを入力します。')}><Textarea value={source} rows={5} disabled={action.busy} onChange={e=>setSource(e.detail.value)}/></FormField>
      <Button disabled={action.busy||!source.trim()} onClick={()=>submit('import')}>{t('Import custom lens','カスタムレンズを取り込む')}</Button>
      {rows.length>0&&<Pick label={t('Imported lens','取り込み済みレンズ')} values={lensOptions(rows)} value={selected} change={setSelected} disabled={action.busy}/>}
      {current&&<KeyValuePairs items={[{label:'ARN',value:current.LensArn},{label:t('Version','バージョン'),value:current.LensVersion||t('Draft','下書き')}]}/>}
      {current&&!current.LensVersion&&<FormField label={t('Version name','バージョン名')}><Input value={version} disabled={action.busy} onChange={e=>setVersion(e.detail.value)}/></FormField>}
      <SpaceBetween direction="horizontal" size="s">
        {current&&!current.LensVersion&&<Button disabled={action.busy||!version} onClick={()=>submit('publish')}>{t('Publish lens','レンズを公開')}</Button>}
        {current&&<Button disabled={action.busy} onClick={()=>setConfirm(true)}>{t('Delete lens','レンズを削除')}</Button>}
      </SpaceBetween>
    </SpaceBetween>
    <Modal visible={confirm} header={t('Delete custom lens','カスタムレンズの削除')} onDismiss={()=>setConfirm(false)}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={()=>setConfirm(false)}>{t('Cancel','キャンセル')}</Button><Button variant="primary" onClick={()=>submit('delete')}>{t('Delete','削除')}</Button></SpaceBetween>}>{current?.LensArn}</Modal>
  </Container>;
}

const liveScope={milestone:'',arn:'',question:''};
export function WorkloadReview({request,region,id,lock,onWorkload}) {
  const {t}=useLocale(),action=useAction(request,region,lock),intent=useIntentToken(),base='/workloads/'+encodeURIComponent(id);
  const [view,setView]=useState(null),[form,setForm]=useState(null),[newName,setNewName]=useState(''),[attach,setAttach]=useState('');
  const [confirm,setConfirm]=useState(false);
  async function read(call,scope){
    const workload=(await call(base)).Workload;
    if(workload?.WorkloadId!==id)throw Error('Unexpected workload identity.');
    const marks=await readPages(call,base+'/milestonesSummaries','MilestoneSummaries','POST');
    const args=scope.milestone?{MilestoneNumber:scope.milestone}:{};
    const reviews=await readPages(call,base+'/lensReviews','LensReviewSummaries','GET',args);
    const arn=reviews.find(r=>r.LensArn===scope.arn)?.LensArn||reviews[0]?.LensArn||'';
    const snapshotQuery=scope.milestone?'?'+new URLSearchParams(args):'';
    const path=base+'/lensReviews/'+encodeURIComponent(arn);
    const summary=arn?(await call(path+snapshotQuery)).LensReview:null;
    const questions=arn?await readPages(call,path+'/answers','AnswerSummaries','GET',args):[];
    const question=questions.find(q=>q.QuestionId===scope.question)?.QuestionId||questions[0]?.QuestionId||'';
    const answer=question?(await call(path+'/answers/'+encodeURIComponent(question)+snapshotQuery)).Answer:null;
    if(arn&&summary?.LensArn!==arn||question&&answer?.QuestionId!==question)throw Error('Unexpected workload review response.');
    return {workload,marks,reviews,questions,summary,answer,scope:{milestone:scope.milestone,arn,question}};
  }
  function accept(data){onWorkload(data.workload);setView(data);setForm(data.answer?{selected:data.answer.SelectedChoices||[],notes:data.answer.Notes||'',applicable:data.answer.IsApplicable}:null)}
  function select(scope){setView(null);setForm(null);action.run(false,c=>read(c,scope),accept)}
  useEffect(()=>{select(liveScope)},[id,region]);
  const scope=view?.scope||liveScope;
  const historical=!!scope.milestone;
  function update(changes){select({...scope,...changes})}
  function write(kind){
    setConfirm(false);
    action.run(true,async call=>{
      const path=base+'/lensReviews/'+encodeURIComponent(scope.arn);
      let after={...scope};
      if(kind==='answer'){
        const result=await call(path+'/answers/'+encodeURIComponent(scope.question),'PATCH',{SelectedChoices:form.applicable?form.selected:[],Notes:form.notes,IsApplicable:form.applicable});
        if(result.WorkloadId!==id||result.LensArn!==scope.arn||result.Answer?.QuestionId!==scope.question)throw Error('Unexpected answer receipt.');
      } else if(kind==='milestone'){
        const result=await call(base+'/milestones','POST',{MilestoneName:newName,ClientRequestToken:intent.get(kind,id,newName)});
        if(result.WorkloadId!==id||!Number.isInteger(result.MilestoneNumber)||result.MilestoneNumber<1)throw Error('Unexpected milestone receipt.');
        after={...scope,milestone:String(result.MilestoneNumber)};
      } else {
        const add=kind==='attach',arn=add?attach.trim():scope.arn;
        await call(base+(add?'/associateLenses':'/disassociateLenses'),'PATCH',{LensAliases:[arn]});
        after={...liveScope,arn:add?arn:''};
      }
      return read(call,after);
    },data=>{intent.clear();accept(data);if(kind==='attach')setAttach('');if(kind==='milestone')setNewName('')},()=>{setView(null);setForm(null)});
  }
  const answer=view?.answer;
  function toggleChoice(choice,on){
    const current=form.selected;
    const choices=on?(choice.endsWith('_no')?[choice]:[...current.filter(v=>!v.endsWith('_no')),choice]):current.filter(v=>v!==choice);
    setForm({...form,selected:choices});
  }
  return <Container header={<Header variant="h2" actions={<Button disabled={action.busy} onClick={()=>select(scope)}>{t('Refresh review','レビューを更新')}</Button>}>{t('Workload review','ワークロードレビュー')}</Header>}>
    <SpaceBetween size="m">
      {action.error&&<Alert type="error">{action.error}</Alert>}
      {view&&<>
        <Pick label={t('Review point','レビューの時点')} values={[{value:'',label:t('Current answers','現在の回答')},...view.marks.map(m=>({value:String(m.MilestoneNumber),label:m.MilestoneName}))]} value={scope.milestone} disabled={action.busy} change={milestone=>update({milestone})}/>
        {!historical&&<FormField label={t('Published custom lens ARN','公開済みカスタムレンズ ARN')}><Input value={attach} disabled={action.busy} onChange={e=>setAttach(e.detail.value)}/></FormField>}
        {!historical&&<Button disabled={action.busy||!attach.trim()} onClick={()=>write('attach')}>{t('Attach lens','レンズを関連付ける')}</Button>}
        {view.reviews.length>0&&<Pick label={t('Review lens','レビューレンズ')} value={scope.arn} values={lensOptions(view.reviews)} disabled={action.busy} change={arn=>update({arn,question:''})}/>}
        {view.summary&&<KeyValuePairs items={[{label:t('Lens version','レンズのバージョン'),value:view.summary.LensVersion},...Object.entries(view.summary.RiskCounts||{}).map(([risk,count])=>({label:risk,value:String(count)}))]}/>}
        {view.questions.length>0&&<Pick label={t('Review question','レビューの質問')} value={scope.question} values={view.questions.map(q=>({value:q.QuestionId,label:q.QuestionTitle}))} disabled={action.busy} change={question=>update({question})}/>}
        {answer&&form&&<>
          <p>{answer.QuestionDescription}</p>
          <KeyValuePairs items={[{label:t('Question risk','質問のリスク'),value:answer.Risk}]}/>
          <Checkbox checked={form.applicable} disabled={historical||action.busy} onChange={e=>setForm({...form,applicable:e.detail.checked})}>{t('Question applies','この質問は該当する')}</Checkbox>
          {(answer.Choices||[]).map(c=><Checkbox key={c.ChoiceId} checked={form.selected.includes(c.ChoiceId)} disabled={historical||action.busy||!form.applicable} onChange={e=>toggleChoice(c.ChoiceId,e.detail.checked)}>{c.Title}</Checkbox>)}
          <FormField label={t('Answer notes','回答のメモ')}><Textarea value={form.notes} readOnly={historical} disabled={action.busy} onChange={e=>setForm({...form,notes:e.detail.value})}/></FormField>
          {!historical&&<Button variant="primary" disabled={action.busy} onClick={()=>write('answer')}>{t('Save answer','回答を保存')}</Button>}
        </>}
        {!historical&&view.summary&&<>
          <FormField label={t('Milestone name','マイルストーン名')}><Input value={newName} disabled={action.busy} onChange={e=>setNewName(e.detail.value)}/></FormField>
          <SpaceBetween direction="horizontal" size="s"><Button disabled={action.busy||newName.trim().length<3} onClick={()=>write('milestone')}>{t('Record milestone','マイルストーンを記録')}</Button><Button disabled={action.busy} onClick={()=>setConfirm(true)}>{t('Detach lens','レンズの関連付けを解除')}</Button></SpaceBetween>
        </>}
      </>}
    </SpaceBetween>
    <Modal visible={confirm} header={t('Detach custom lens','カスタムレンズの関連付け解除')} onDismiss={()=>setConfirm(false)}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={()=>setConfirm(false)}>{t('Cancel','キャンセル')}</Button><Button variant="primary" onClick={()=>write('detach')}>{t('Detach','解除')}</Button></SpaceBetween>}>{t('The lens is hidden from the current review. Reattaching it restores the saved answers. Recorded milestones stay unchanged.','このレンズは現在のレビューから外れます。再度関連付けると保存した回答が戻ります。マイルストーンは変わりません。')}</Modal>
  </Container>;
}
