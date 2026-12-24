import React,{useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Textarea from '@cloudscape-design/components/textarea';
import {batchDefinitionInput,fargateSizes,newDefinition,runnableImage} from './batch-job-definitions.mjs';

export default function BatchJobDefinitionForm({busy,error,onCancel,onCreate,t}){
 const [values,setValues]=useState(newDefinition),[invalid,setInvalid]=useState([]);
 const fargate=values.platform==='FARGATE';
 function change(next){setValues(current=>({...current,...next}));setInvalid(current=>current.filter(field=>!(field in next)))}
 function submit(event){
  event.preventDefault();
  if(busy)return;
  const result=batchDefinitionInput(values);
  setInvalid(result.invalid);
  if(result.input)onCreate(result.input);
 }
 const field=(key,label,problem,control,description)=><FormField key={key} controlId={'catalog-field-'+key} label={label} description={description}
  stretch={key==='program'} errorText={invalid.includes(key)?problem:undefined}>{control}</FormField>;
 const input=(key,label,maxLength,problem,{inputMode,...more}={})=>field(key,label,problem,<Input value={values[key]} disabled={busy} inputMode={inputMode}
  nativeInputAttributes={{maxLength,'aria-required':true}} onChange={e=>change({[key]:e.detail.value})}/>,more.description);
 const select=(key,label,options,next=value=>({[key]:value}))=>field(key,label,undefined,<Select disabled={busy} options={options}
  selectedOption={options.find(option=>option.value===values[key])} onChange={e=>change(next(e.detail.selectedOption.value))}/>);
 const choices=list=>list.map(value=>({value,label:value}));
 return <form onSubmit={submit}><Form errorText={error||undefined} errorIconAriaLabel={t('Error','エラー')}
  actions={<SpaceBetween direction="horizontal" size="xs">
   <Button formAction="none" variant="link" disabled={busy} onClick={onCancel}>{t('Cancel','キャンセル')}</Button>
   <Button formAction="submit" variant="primary" loading={busy}>{t('Create','作成')}</Button>
  </SpaceBetween>}>
  <SpaceBetween size="l">
   <Alert type="info">{fargate?
    t('A submitted job runs this program in the simulator’s own Python 3.12, for up to 30 seconds. No image is pulled, and only the standard library is available. The job queue needs a VALID Fargate compute environment.',
     '送信したジョブは、このプログラムをシミュレーター内蔵の Python 3.12 で最長30秒間実行します。イメージは取得せず、標準ライブラリだけを使えます。ジョブキューには VALID の Fargate コンピューティング環境が必要です。'):
    t('An EC2 job definition is stored, but its jobs never run and stay RUNNABLE, because the simulator starts no EC2 instances.',
     'EC2 のジョブ定義は保存されますが、シミュレーターは EC2 インスタンスを起動しないため、ジョブは実行されず RUNNABLE のままになります。')}</Alert>
   <Container header={<Header variant="h2">{t('Job definition settings','ジョブ定義の設定')}</Header>}>
    <SpaceBetween size="m">
     {select('platform',t('Platform','プラットフォーム'),[{value:'FARGATE',label:t('Fargate (runs a Python program)','Fargate（Python プログラムを実行）')},{value:'EC2',label:t('EC2 (configuration only)','EC2（設定のみ）')}])}
     {input('jobDefinitionName',t('Job definition name','ジョブ定義名'),128,t('Use 1 to 128 letters, digits, hyphens or underscores.','英数字、ハイフン、アンダースコアを1〜128文字で入力してください。'))}
     {fargate?<SpaceBetween size="m">
      <FormField controlId="catalog-field-runnable-image" label={t('Image name','イメージ名')}><Input value={runnableImage} readOnly/></FormField>
      {field('program',t('Python program','Python プログラム'),t('Enter the program.','プログラムを入力してください。'),
       <Textarea value={values.program} disabled={busy} rows={8} spellcheck={false} ariaRequired onChange={e=>change({program:e.detail.value})}/>,
       t('Runs as python3 -c. Exit status 0 means SUCCEEDED.','python3 -c で実行します。終了コード 0 で SUCCEEDED になります。'))}
      {input('executionRoleArn',t('Execution role ARN','実行ロールの ARN'),600,t('Enter the ARN of an IAM role.','IAM ロールの ARN を入力してください。'),
       {description:t('The role must trust ecs-tasks.amazonaws.com and allow logs:CreateLogStream and logs:PutLogEvents. It writes the output to the log group /aws/batch/job.',
        'ecs-tasks.amazonaws.com を信頼し、logs:CreateLogStream と logs:PutLogEvents を許可するロールです。出力をロググループ /aws/batch/job に書き込みます。')})}
      {select('fargateVcpus',t('vCPUs','vCPU 数'),choices(['0.25','0.5','1','2','4','8','16','32']),value=>({fargateVcpus:value,fargateMemory:fargateSizes[value][0]}))}
      {select('fargateMemory',t('Memory (MiB)','メモリ (MiB)'),choices(fargateSizes[values.fargateVcpus]))}
     </SpaceBetween>:<SpaceBetween size="m">
      {input('image',t('Image name','イメージ名'),255,t('Enter a repository name with an optional tag (no digest, URL or registry port).','リポジトリ名と任意のタグを指定してください。ダイジェスト、URL、レジストリのポートは使えません。'))}
      {input('vcpus',t('vCPUs','vCPU 数'),10,t('Enter a whole number from 1 to 2,147,483,647.','1〜2,147,483,647の整数を入力してください。'),{inputMode:'numeric'})}
      {input('memoryMiB',t('Memory (MiB)','メモリ (MiB)'),10,t('Enter a whole number from 4 to 2,147,483,647.','4〜2,147,483,647の整数を入力してください。'),{inputMode:'numeric'})}
     </SpaceBetween>}
    </SpaceBetween>
   </Container>
  </SpaceBetween>
 </Form></form>;
}
