import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';

const queryNames=['GetCostAndUsage','GetDimensionValues','GetTags','GetCostForecast'];
const dimensions=['SERVICE','REGION','USAGE_TYPE','LINKED_ACCOUNT'];
const dateAt=offset=>new Date(Date.now()+offset*86400000).toISOString().slice(0,10);
const options=values=>values.map(value=>({label:value,value}));

export default function CostExplorer({call,queries,t}) {
  const [form,setForm]=useState(()=>({operation:queryNames[0],start:dateAt(0),end:dateAt(1),dimension:'SERVICE',group:'',key:'',filterKey:'',filterValue:''}));
  const [result,setResult]=useState(null),[error,setError]=useState(''),[loading,setLoading]=useState(false);
  const revision=useRef(0);
  useEffect(()=>()=>{revision.current++},[]);
  const change=(key,value)=>{
    revision.current++;
    setForm(previous=>({...previous,[key]:value}));
    setResult(null);setError('');setLoading(false);
  };
  const textField=(label,key)=><FormField label={label} controlId={'ce-'+key}><Input value={form[key]} onChange={e=>change(key,e.detail.value)}/></FormField>;
  const selectField=(label,key,choices)=><FormField label={label} controlId={'ce-'+key}><Select
    selectedOption={choices.find(option=>option.value===form[key])} options={choices} onChange={e=>change(key,e.detail.selectedOption.value)}/></FormField>;
  async function run(token){
    const epoch=++revision.current;
    const input={TimePeriod:{Start:form.start,End:form.end}};
    if(form.filterKey)input.Filter={Tags:{Key:form.filterKey,Values:[form.filterValue]}};
    if(form.operation==='GetCostAndUsage'){
      input.Granularity='DAILY';input.Metrics=['UnblendedCost','UsageQuantity'];
      if(form.group)input.GroupBy=[form.group==='TAG'?{Type:'TAG',Key:form.key}:{Type:'DIMENSION',Key:form.group}];
    }else if(form.operation==='GetCostForecast'){
      input.Granularity='DAILY';input.Metric='UNBLENDED_COST';
    }else if(form.operation==='GetDimensionValues')input.Dimension=form.dimension;
    else if(form.key)input.TagKey=form.key;
    if(token)input.NextPageToken=token;
    setError('');setLoading(true);setResult(null);
    try{
      const data=await call(queries[form.operation],input);
      if(epoch!==revision.current)return;
      if(data.__type)throw Error(data.message||data.Message||data.__type);
      setResult(data);
    }catch(ex){if(epoch===revision.current)setError(ex.message)}
    finally{if(epoch===revision.current)setLoading(false)}
  }
  const reportRows=[];
  if(result?.ResultsByTime)for(const day of result.ResultsByTime){
    for(const group of day.Groups||[{Keys:[],Metrics:day.Total}]){
      reportRows.push({day:day.TimePeriod.Start,group:group.Keys.join(' · '),cost:group.Metrics.UnblendedCost.Amount,bytes:group.Metrics.UsageQuantity.Amount});
    }
  }
  if(result?.ForecastResultsByTime)for(const day of result.ForecastResultsByTime)reportRows.push({day:day.TimePeriod.Start,cost:day.MeanValue});
  const columns=[{id:'day',header:t('UTC day','UTC 日付'),cell:r=>r.day,isRowHeader:true},
    ...(form.group&&form.operation==='GetCostAndUsage'?[{id:'group',header:t('Group','グループ'),cell:r=>r.group}]:[]),
    {id:'cost',header:t('Synthetic cost (USD)','演習用費用 (USD)'),cell:r=>r.cost},
    ...(form.operation==='GetCostAndUsage'?[{id:'bytes',header:t('Observed bytes','測定バイト数'),cell:r=>r.bytes}]:[])];
  const values=result?.Tags||result?.DimensionValues?.map(item=>item.Value);
  return <Container header={<Header variant="h2">{t('Cost Explorer reports','Cost Explorer レポート')}</Header>}>
    <SpaceBetween size="m">
      <ColumnLayout columns={3}>
        {selectField(t('Cost Explorer operation','Cost Explorer 操作'),'operation',options(queryNames))}
        {textField(t('Start date (UTC)','開始日 (UTC)'),'start')}
        {textField(t('End date (exclusive, UTC)','終了日 (当日を含まない、UTC)'),'end')}
      </ColumnLayout>
      <ColumnLayout columns={2}>
        {form.operation==='GetDimensionValues'&&selectField(t('Dimension','ディメンション'),'dimension',options(dimensions))}
        {form.operation==='GetCostAndUsage'&&selectField(t('Group by','グループ化'),'group',[{label:t('No grouping','グループ化なし'),value:''},...options(['SERVICE','USAGE_TYPE','LINKED_ACCOUNT','TAG'])])}
        {(form.operation==='GetTags'||form.operation==='GetCostAndUsage'&&form.group==='TAG')&&textField(t('Tag key','タグキー'),'key')}
        {textField(t('Filter tag key','絞り込みタグキー'),'filterKey')}
        {form.filterKey&&textField(t('Filter tag value','絞り込みタグ値'),'filterValue')}
      </ColumnLayout>
      <Button loading={loading} onClick={()=>run()}>{t('Run cost query','費用クエリを実行')}</Button>
      {error&&<Alert type="error">{error}</Alert>}
      {result&&<SpaceBetween size="s">
        {values?<Table items={values} columnDefinitions={[{id:'value',header:t('Value','値'),cell:value=>value,isRowHeader:true}]} empty={t('No matching values','一致する値はありません')}/>
          :<Table items={reportRows} columnDefinitions={columns} empty={t('No matching groups','一致するグループはありません')}/>}
        {result.Total&&<strong>{t('Forecast total','予測合計')} {result.Total.Amount} {result.Total.Unit}</strong>}
        {result.NextPageToken&&<Button onClick={()=>run(result.NextPageToken)}>{t('Next report page','レポートの次のページ')}</Button>}
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
