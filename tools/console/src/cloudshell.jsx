import React, {useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ButtonDropdown from '@cloudscape-design/components/button-dropdown';
import Header from '@cloudscape-design/components/header';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {useLocale} from './i18n.jsx';
import {createCloudShellClient} from './cloudshell-client.mjs';
import TerminalScreen from './terminal-screen.jsx';

// The state of the machine, in the words of the page.
const phases={
  starting:['loading','Starting','起動中'],
  connecting:['loading','Connecting','接続中'],
  open:['success','Running','実行中'],
  closed:['stopped','The shell has ended','シェルは終了しました'],
  stopping:['loading','Stopping','停止中'],
  stopped:['stopped','Stopped','停止済み'],
  refused:['error','Not available','利用できません'],
  signedout:['stopped','Signed out','サインアウト済み'],
};
const reasons={
  idle:['It stopped after 20 minutes without input.','20 分間入力がなかったため、停止しました。'],
  requested:['It stopped on request.','操作によって停止しました。'],
  ended:['It stopped after 12 hours, or because the machine was switched off.','12 時間が過ぎたか、マシンの電源が切れたため、停止しました。'],
  failed:['The machine did not start.','マシンを起動できませんでした。'],
};
const gone=['The machine does not run any more.','マシンはもう動いていません。'];

export default function CloudShell({region}) {
  const {t}=useLocale();
  const [state,setState]=useState({phase:'starting',status:null,message:''}),[asked,setAsked]=useState(''),[error,setError]=useState('');
  const client=useRef(null),screen=useRef(null),again=useRef(null);
  const {phase,status,message}=state;
  useEffect(()=>{
    const shell=createCloudShellClient({request:(...call)=>fetch(...call),socket:url=>new WebSocket(url),origin:location.origin,onState:setState,
      size:()=>screen.current.size(),onClear:()=>screen.current.clear(),onOutput:(bytes,earlier)=>screen.current.write(bytes,earlier)});
    client.current=shell;
    void shell.open();
    return()=>shell.dispose();
  },[]);
  useEffect(()=>{
    if(phase==='open')screen.current.focus();
    else again.current?.focus(); // Enter opens the next shell.
  },[phase]);
  function act(action){
    setError('');
    try{action(client.current);}catch(e){setError(e.message);}
  }
  async function confirm(){
    const restart=asked==='restart',shell=client.current;
    setAsked('');
    if(await shell.stop()&&restart)void shell.open();
  }
  const [kind,...text]=phases[phase],restarting=asked==='restart';
  const reopen=label=><Button ref={again} onClick={()=>act(shell=>void shell.open())}>{label}</Button>;
  return <SpaceBetween size="s">
    <Header variant="h1" description={t('A shell with the AWS CLI, signed in with your role.','あなたのロールでサインイン済みの AWS CLI を使えるシェルです。')}
      actions={<SpaceBetween direction="horizontal" size="s" alignItems="center">
        <StatusIndicator type={kind}>{t(...text)}</StatusIndicator><Box color="text-body-secondary">{status?.Region??region}</Box>
        <ButtonDropdown disabled={!['open','closed'].includes(phase)} onItemClick={({detail})=>setAsked(detail.id)}
          items={[{id:'restart',text:t('Restart','再起動')},{id:'stop',text:t('Stop','停止')}]}>{t('Actions','アクション')}</ButtonDropdown>
      </SpaceBetween>}>CloudShell</Header>
    {phase==='closed'&&<Alert type="info" action={reopen(t('Open a shell','シェルを開く'))}>{t('The shell has ended, or the connection was lost. The machine and its files are still there.','シェルが終了したか、接続が切れました。マシンとファイルは残っています。')}</Alert>}
    {phase==='stopped'&&<Alert type="info" action={reopen(t('Start','起動'))}>{t(...reasons[status.Reason]??gone)}{t(' Its files are deleted.','ファイルは削除されています。')}</Alert>}
    {phase==='refused'&&<Alert type="error" action={reopen(t('Try again','もう一度試す'))}>{message}</Alert>}
    {phase==='signedout'&&<Alert type="warning">{t('Your sign-in has ended. Open the console again from the page of the exercise.','サインインの期限が切れました。演習のページから、もう一度コンソールを開いてください。')}</Alert>}
    {phase==='open'&&status.SignedIn===false&&<Alert type="warning">{t('The AWS CLI has no credentials, because your role lacks cloudshell:PutCredentials.','ロールに cloudshell:PutCredentials がないため、AWS CLI に認証情報がありません。')}</Alert>}
    {error&&<Alert type="error" dismissible onDismiss={()=>setError('')}>{error}</Alert>}
    <TerminalScreen ref={screen} label={t('Terminal','ターミナル')} height="max(320px, calc(100dvh - 350px))"
      notice={phase==='starting'&&t('Preparing your terminal. This can take about two minutes.','ターミナルを準備しています。2 分ほどかかることがあります。')}
      onInput={text=>act(shell=>shell.input(text))} onResize={(rows,cols)=>client.current?.resize(rows,cols)}/>
    <Box color="text-body-secondary" fontSize="body-s">{t('The shell goes on when you leave this page. The machine stops after 20 minutes without input, and its files are deleted then.','このページを離れても、シェルは動き続けます。入力が 20 分間ないとマシンは停止し、そのときにファイルも削除されます。')}</Box>
    <Modal visible={asked!==''} onDismiss={()=>setAsked('')} header={restarting?t('Restart CloudShell','CloudShell を再起動'):t('Stop CloudShell','CloudShell を停止')} closeAriaLabel={t('Close dialog','ダイアログを閉じる')}
      footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs"><Button variant="link" onClick={()=>setAsked('')}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" onClick={confirm}>{restarting?t('Restart','再起動'):t('Stop','停止')}</Button></SpaceBetween></Box>}>
      {t('Every shell of your role ends, and all files in the machine are deleted.','同じロールで使っているすべてのシェルが終了し、マシンの中のファイルはすべて削除されます。')}
    </Modal>
  </SpaceBetween>;
}
