import {useLocale} from './i18n.jsx';
import React,{useEffect,useLayoutEffect,useRef,useState} from 'react';
import {disableMotion} from '@cloudscape-design/global-styles';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import DateRangePicker from '@cloudscape-design/components/date-range-picker';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Form from '@cloudscape-design/components/form';
import Grid from '@cloudscape-design/components/grid';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Link from '@cloudscape-design/components/link';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import TextFilter from '@cloudscape-design/components/text-filter';
import {logRangeUnits,logTimeBounds,logTimeProblem,relativeLogRanges} from './cloudwatch-logs-range.mjs';

const identifier=value=><span className="resource-identifier">{value}</span>;
const date=value=>value===undefined?'—':new Date(value).toISOString();
// Uses the same native Logs JSON API as SDK clients. Parent remounts on identity
// or region change, matching the other service views, and supplies authenticated
// request rather than granting this component independent token authority.
export default function CloudWatchLogsView({region,request,onSaving,onLocation,readOnly=false}) {
 const {t,locale}=useLocale();
 const motionRoot=useRef(null);
 // Keep alert text opaque from its first paint without changing other views.
 useLayoutEffect(()=>{const target=motionRoot.current;if(!target)return;disableMotion(true,target);return()=>disableMotion(false,target)},[]);
 const [groups,setGroups]=useState([]),[group,setGroup]=useState(null),[streams,setStreams]=useState([]),[stream,setStream]=useState(null),[events,setEvents]=useState([]),[next,setNext]=useState(''),[mode,setMode]=useState(''),[name,setName]=useState(''),[message,setMessage]=useState(''),[filter,setFilter]=useState(''),[busy,setBusy]=useState(false),[loading,setLoading]=useState(false),[error,setError]=useState(''),[notice,setNotice]=useState('');
 const [range,setRange]=useState(null),[expanded,setExpanded]=useState([]);
 // Every page of one read has the same bounds, which the page token requires.
 const bounds=useRef({});
 const retention=({retentionInDays:days})=>days?t(days===1?"1 day":days+" days",days+" 日"):t("Never expire","無期限");
 const revision=useRef(0),alive=useRef(true),abort=useRef(new AbortController());
 const call=async(operation,input={})=>{const response=await request('/',{method:'POST',signal:abort.current.signal,headers:{'Content-Type':'application/x-amz-json-1.1','X-Amz-Target':'Logs_20140328.'+operation,'X-Simulator-Service':'logs','X-Simulator-Region':region},body:JSON.stringify(input)});const body=await response.text();return body?JSON.parse(body):{}};
 const readAll=async(operation,field,input,current)=>{const items=[];let position;do{const page=await call(operation,{...input,limit:50,...(position?{nextToken:position}:{})});items.push(...page[field]);position=page.nextToken}while(position&&current());return items};
 async function browse(selectedGroup=null,selectedStream=null,token='',selectedRange=null) {
  const generation=++revision.current;setLoading(true);setError('');
  try {
   if(selectedStream){const limits=token?bounds.current:logTimeBounds(selectedRange);const page=await call('GetLogEvents',{logGroupName:selectedGroup.logGroupName,logStreamName:selectedStream.logStreamName,startFromHead:true,limit:100,...limits,...(token?{nextToken:token}:{})});if(alive.current&&generation===revision.current){bounds.current=limits;setRange(selectedRange);setExpanded([]);setGroup(selectedGroup);setStream(selectedStream);setEvents(page.events.map((event,position)=>({...event,position})));setNext(page.nextForwardToken===token?'':page.nextForwardToken);setMode('');if(selectedStream!==stream)setFilter('')}}
   else {
    const current=()=>alive.current&&generation===revision.current;
    const items=selectedGroup?await readAll('DescribeLogStreams','logStreams',{logGroupName:selectedGroup.logGroupName},current):[];
    // A group that is already shown is read again, so that its details are not older than its streams.
    const found=!selectedGroup||selectedGroup===group?await readAll('DescribeLogGroups','logGroups',{},current):null;
    if(current()){if(found)setGroups(found);setGroup(selectedGroup&&(found?.find(item=>item.logGroupName===selectedGroup.logGroupName)??selectedGroup));setStream(null);setStreams(items);setMode('');setFilter('')}
   }
  }catch(e){if(alive.current&&generation===revision.current)setError(e.message)}finally{if(alive.current&&generation===revision.current)setLoading(false)}
 }
 useEffect(()=>{browse();return()=>{alive.current=false;revision.current++;abort.current.abort();onSaving?.(false)}},[]);
 const open=value=>{setMode(value);setName('');setMessage(value==='event'?JSON.stringify([{timestamp:Date.now(),message:'Example log event'}],null,2):'');setError('');setNotice('')};
 async function submit(event){event.preventDefault();if(busy||readOnly)return;setBusy(true);onSaving?.(true);setError('');try{if(mode==='group')await call('CreateLogGroup',{logGroupName:name,logGroupClass:'STANDARD'});else if(mode==='stream')await call('CreateLogStream',{logGroupName:group.logGroupName,logStreamName:name});else if(mode==='delete'){if(name!==group.logGroupName)throw new Error('Enter the exact log group name.');await call('DeleteLogGroup',{logGroupName:group.logGroupName})}else if(mode==='event'){const parsed=JSON.parse(message);if(!Array.isArray(parsed))throw new Error('Enter a JSON array of timestamp and message objects.');const result=await call('PutLogEvents',{logGroupName:group.logGroupName,logStreamName:stream.logStreamName,logEvents:parsed});if(result.rejectedLogEventsInfo)setNotice('Some events were rejected by timestamp: '+JSON.stringify(result.rejectedLogEventsInfo))}if(alive.current)await browse(mode==='group'||mode==='delete'?null:group,mode==='event'?stream:null,'',mode==='event'?range:null)}catch(e){if(alive.current)setError(e.message)}finally{if(alive.current){setBusy(false);onSaving?.(false)}}}
 const modeTitle=mode==='group'?t("Create log group","ロググループを作成"):mode==='stream'?t("Create log stream","ログストリームを作成"):mode==='delete'?t("Delete log group","ロググループを削除"):mode==='event'?t("Add log events (simulator)","ログイベントを追加（シミュレーター）"):'';
 const shownEvents=events.filter(event=>event.message.includes(filter)),allOpen=shownEvents.length>0&&shownEvents.every(event=>expanded.includes(event.position));
 const rangeProblems={amount:t("Enter a whole number above zero.","1 以上の整数を入力してください。"),choose:t("Choose a time range.","期間を選択してください。"),dates:t("Enter a start and an end.","開始と終了を入力してください。"),epoch:t("The range must start in 1970 or later.","開始は 1970 年以降にしてください。"),order:t("The start must not be after the end.","開始は終了以前にしてください。")};
 // The page shell shows where this view is. An item leads back to its page.
 const show=useRef();show.current=depth=>browse(depth>0?group:null,depth>1?stream:null,'',depth>1?range:null);
 const trail=JSON.stringify([group?.logGroupName,stream?.logStreamName,modeTitle].filter(Boolean));
 useEffect(()=>{onLocation?.({trail:JSON.parse(trail),open:depth=>show.current(depth)})},[trail]);
 useEffect(()=>()=>onLocation?.(null),[]);
 // Preserve returned timestamp diagnostics; translate only the local notice prefix.
 const rejectionNotice="Some events were rejected by timestamp: ";
 const renderedNotice=notice.startsWith(rejectionNotice)?t(rejectionNotice,"タイムスタンプにより一部のイベントが拒否されました: ")+notice.slice(rejectionNotice.length):notice;
 const actions=<SpaceBetween direction="horizontal" size="xs"><Button formAction="none" disabled={busy||loading} iconName="refresh" ariaLabel={t("Refresh CloudWatch Logs","CloudWatch Logs を更新")} onClick={()=>browse(group,stream,'',range)}/>{!readOnly&&group&&!stream&&<Button formAction="none" disabled={busy} onClick={()=>open('delete')}>{t("Delete log group","ロググループを削除")}</Button>}{!readOnly&&<Button formAction="none" variant="primary" disabled={busy||loading} onClick={()=>open(stream?'event':group?'stream':'group')}>{stream?t("Add log events (simulator)","ログイベントを追加（シミュレーター）"):group?t("Create log stream","ログストリームを作成"):t("Create log group","ロググループを作成")}</Button>}</SpaceBetween>;
 return <div data-cloudwatch-motion ref={motionRoot}><SpaceBetween size="l"><Alert type="info">{t("Unofficial local CloudWatch Logs simulator. Standard log groups hold the output of Lambda functions and events that the SDK sends. Log metric filters, Logs Insights and data protection are unavailable. Set the retention with the SDK or CloudFormation.","非公式のローカル CloudWatch Logs シミュレーターです。Standard ロググループに、Lambda 関数の出力と、SDK から送ったイベントを保存します。メトリクスフィルター、Logs Insights、データ保護は未対応です。保持期間は SDK または CloudFormation で設定します。")}</Alert>{error&&<Alert type="error" dismissible onDismiss={()=>setError('')}>{error}</Alert>}{notice&&<Alert type="warning">{renderedNotice}</Alert>}{mode?<ContentLayout header={<Header variant="h1">{modeTitle}</Header>}><form onSubmit={submit}><Form actions={<SpaceBetween direction="horizontal" size="xs"><Button formAction="none" disabled={busy} onClick={()=>setMode('')}>{t("Cancel","キャンセル")}</Button><Button formAction="submit" variant="primary" loading={busy}>{mode==='delete'?t("Delete","削除"):mode==='event'?t("Send events","イベントを送信"):t("Create","作成")}</Button></SpaceBetween>}><Container><SpaceBetween size="l">{mode==='event'?<><Alert type="info">{t("This explicit ingestion helper is simulator functionality; it does not claim to reproduce an AWS console upload flow. Batch timestamps must increase and span at most 24 hours.","この取り込み補助機能はシミュレーター独自のもので、AWS コンソールのアップロード操作を再現するものではありません。バッチ内の timestamp は昇順で、24 時間以内の範囲にしてください。")}</Alert><FormField label={t("Log events JSON","ログイベント JSON")} description={t("An array of timestamp and message objects. Timestamps use current epoch milliseconds.","timestamp と message を持つオブジェクトの配列です。timestamp は現在の Unix 時刻をミリ秒で指定します。")}><Textarea value={message} rows={10} onChange={({detail})=>setMessage(detail.value)}/></FormField></>:<FormField label={mode==='delete'?t("Enter the log group name to confirm","確認のためロググループ名を入力"):mode==='group'?t("Log group name","ロググループ名"):t("Log stream name","ログストリーム名")} description={mode==='delete'?t("Permanently deletes this group, its streams and all events.","このグループと、その中のストリームおよびすべてのイベントを完全に削除します。"):mode==='group'?t("Standard class; events never expire until the SDK sets a retention. Tags and KMS encryption are unsupported.","クラスは Standard、保持期間は無期限です。保持期間は SDK で変更できます。タグと KMS 暗号化は未対応です。"):t("1–512 characters, excluding colon and asterisk.","コロンとアスタリスクを除く 1～512 文字です。")}><Input value={name} onChange={({detail})=>setName(detail.value)}/></FormField>}</SpaceBetween></Container></Form></form></ContentLayout>:stream?<ContentLayout header={<Header variant="h1" actions={actions}>{t("Log events","ログイベント")}</Header>}><SpaceBetween size="l">
  <KeyValuePairs columns={2} items={[{label:t("Log group","ロググループ"),value:identifier(group.logGroupName)},{label:t("Log stream","ログストリーム"),value:identifier(stream.logStreamName)}]}/>
  <Table loading={loading} items={shownEvents} trackBy="position" cellVerticalAlign="top" ariaLabels={{tableLabel:t("Log events","ログイベント")}} columnDefinitions={[
    {id:'open',header:t("Details","詳細"),width:90,minWidth:80,cell:e=><Button formAction="none" variant="inline-icon" iconName={expanded.includes(e.position)?'caret-down-filled':'caret-right-filled'} ariaExpanded={expanded.includes(e.position)} ariaLabel={t("Event details: ","イベントの詳細: ")+date(e.timestamp)+' ('+(e.position+1)+')'} onClick={()=>setExpanded(expanded.includes(e.position)?expanded.filter(p=>p!==e.position):[...expanded,e.position])}/>},
    {id:'time',header:t("Timestamp (UTC)","タイムスタンプ（UTC）"),width:230,minWidth:180,cell:e=>date(e.timestamp)},
    {id:'message',header:t("Message","メッセージ"),minWidth:300,cell:e=>expanded.includes(e.position)
      ?<SpaceBetween size="xs"><span className="log-event-message">{e.message}</span><Box color="text-body-secondary" fontSize="body-s">{t("Ingestion time","取り込み時刻")}: {date(e.ingestionTime)}</Box></SpaceBetween>
      :<span className="log-event-message log-event-message--closed">{e.message}</span>}]}
    header={<Header variant="h2" counter={'('+(filter?shownEvents.length+'/':'')+events.length+')'} description={t("Shows at most 100 events at a time, the oldest first.","一度に表示するのは最大 100 件で、古い順です。")} actions={<Button formAction="none" disabled={loading||!shownEvents.length} onClick={()=>setExpanded(allOpen?[]:shownEvents.map(e=>e.position))}>{allOpen?t("Collapse all","すべて折りたたむ"):t("Expand all","すべて展開")}</Button>}>{t("Events","イベント")}</Header>}
    filter={<Grid gridDefinition={[{colspan:{default:12,xxs:6}},{colspan:{default:12,xxs:6}}]}>
      <FormField label={t("Filter the shown events","表示中のイベントを絞り込む")} description={t("Finds exact text in this page only, not filter patterns.","このページのイベントだけを、文字列の一致で絞り込みます。フィルターパターンには対応していません。")}><TextFilter filteringText={filter} filteringAriaLabel={t("Filter the shown events","表示中のイベントを絞り込む")} onChange={({detail})=>setFilter(detail.filteringText)}/></FormField>
      <FormField label={t("Time range (UTC)","期間（UTC）")} description={t("Reads the events of this range from the whole log stream.","ログストリーム全体から、この期間のイベントを読み取ります。")}><DateRangePicker value={range} disabled={busy} expandToViewport onChange={({detail})=>browse(group,stream,'',detail.value)} placeholder={t("All time","全期間")} relativeOptions={relativeLogRanges} customRelativeRangeUnits={logRangeUnits} getTimeOffset={()=>0} absoluteFormat="iso" dateInputFormat="iso" locale={locale} isValidRange={value=>{const problem=logTimeProblem(value);return problem?{valid:false,errorMessage:rangeProblems[problem]}:{valid:true}}}/></FormField></Grid>}
    empty={<Box textAlign="center" padding="l">{filter?t("No event on this page has this text.","この文字列を含むイベントは、このページにありません。"):t("No log events in this page.","このページにログイベントはありません。")}</Box>}/>
  <Button formAction="none" disabled={busy||!next} onClick={()=>loading||browse(group,stream,next,range)}>{t("Next events","次のイベント")}</Button></SpaceBetween></ContentLayout>
 :group?<ContentLayout header={<Header variant="h1" actions={actions}>{identifier(group.logGroupName)}</Header>}><SpaceBetween size="l">
  <Container header={<Header variant="h2">{t("Log group details","ロググループの詳細")}</Header>}><KeyValuePairs columns={2} items={[{label:'ARN',value:identifier(group.logGroupArn)},{label:t("Creation time (UTC)","作成時刻（UTC）"),value:date(group.creationTime)},{label:t("Log class","ログクラス"),value:group.logGroupClass},{label:t("Retention","保持期間"),value:retention(group)}]}/></Container>
  <Table loading={loading} items={streams.filter(s=>s.logStreamName.includes(filter))} trackBy="logStreamName" ariaLabels={{tableLabel:t("Log streams","ログストリーム")}} columnDefinitions={[{id:'name',header:t("Log stream","ログストリーム"),cell:s=><Link href="#" onFollow={e=>{e.preventDefault();browse(group,s)}}>{s.logStreamName}</Link>},{id:'last',header:t("Last event time (UTC)","最終イベント時刻（UTC）"),cell:s=>date(s.lastEventTimestamp)},{id:'created',header:t("Creation time (UTC)","作成時刻（UTC）"),cell:s=>date(s.creationTime)}]} header={<Header variant="h2" counter={'('+streams.length+')'}>{t("Log streams","ログストリーム")}</Header>} filter={<TextFilter filteringText={filter} filteringPlaceholder={t("Find log streams","ログストリームを検索")} filteringAriaLabel={t("Find log streams","ログストリームを検索")} onChange={({detail})=>setFilter(detail.filteringText)}/>} empty={<Box textAlign="center" padding="l">{t("No log streams.","ログストリームはありません。")}</Box>}/></SpaceBetween></ContentLayout>
 :<ContentLayout header={<Header variant="h1">{t("Log management","ログ管理")}</Header>}><Table loading={loading} items={groups.filter(g=>g.logGroupName.includes(filter))} trackBy="logGroupName" ariaLabels={{tableLabel:t("Log groups","ロググループ")}} columnDefinitions={[{id:'name',header:t("Log group","ロググループ"),cell:g=><Link href="#" onFollow={e=>{e.preventDefault();browse(g)}}>{g.logGroupName}</Link>},{id:'class',header:t("Log class","ログクラス"),cell:g=>g.logGroupClass},{id:'retention',header:t("Retention","保持期間"),cell:retention},{id:'size',header:t("Stored bytes","保存済みバイト数"),cell:g=>g.storedBytes}]} header={<Header variant="h2" actions={actions} counter={'('+groups.length+')'}>{t("Log groups","ロググループ")}</Header>} filter={<TextFilter filteringText={filter} filteringPlaceholder={t("Find log groups","ロググループを検索")} filteringAriaLabel={t("Find log groups","ロググループを検索")} onChange={({detail})=>setFilter(detail.filteringText)}/>} empty={<Box textAlign="center" padding="l">{t("No log groups.","ロググループはありません。")}</Box>}/></ContentLayout>}</SpaceBetween></div>
}
