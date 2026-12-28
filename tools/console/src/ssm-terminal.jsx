import React, {useEffect,useRef,useState} from 'react';
import {createTerminalClient} from './ssm-terminal-client.mjs';
import TerminalScreen from './terminal-screen.jsx';

// The one-use token of the data channel never gets into the URL.
export default function SSMTerminal() {
  const [context,setContext]=useState(null), [phase,setPhase]=useState('idle');
  const [error,setError]=useState('');
  const client=useRef(null), screen=useRef(null);
  useEffect(()=>{
    let active=true;
    const connection=createTerminalClient({request:fetch,socket:url=>new WebSocket(url),origin:location.origin,
      onOutput:bytes=>{if(active)screen.current.write(bytes);},onState:value=>{if(active)setPhase(value);}});
    client.current=connection;
    fetch('/_simulator/v1/terminal-context',{credentials:'same-origin',redirect:'error'}).then(async response=>{
      if(!response.ok)throw Error('A participant terminal handoff is required.');
      const value=await response.json();
      if(typeof value.Target!=='string'||!/^i-[a-f0-9]+$/.test(value.Target)||typeof value.Region!=='string')throw Error('Invalid terminal scope.');
      if(active)setContext(value);
    }).catch(e=>{if(active)setError(e.message);});
    return()=>{active=false;connection.dispose();client.current=null;};
  },[]);
  useEffect(()=>{
    if(phase!=='open')return;
    const {rows,cols}=screen.current.size();
    resize(rows,cols);
    screen.current.focus();
  },[phase]);
  async function act(action){
    const connection=client.current;
    if(!connection)return;
    setError('');
    try{await action(connection);}catch(e){if(client.current===connection)setError(e.message);}
  }
  function resize(rows,cols){void act(connection=>{if(connection.phase==='open')connection.resize(rows,cols);});}
  async function signOut(connection){
    connection.dispose();
    if(client.current!==connection)return;
    setPhase('disconnected');
    const response=await fetch('/_simulator/logout',{method:'POST',credentials:'same-origin',redirect:'error'});
    if(client.current!==connection)return;
    if(!response.ok)throw Error('Sign out failed. The local connection is closed; remote session termination is not confirmed.');
    location.assign('/_simulator/terminal');
  }
  return <main style={{padding:24,maxWidth:1000,margin:'auto'}}>
    <h1>Local guest terminal / ローカルゲスト端末</h1>
    <p>Participant-scoped Simulator session. Not AWS Session Manager plugin compatible. Closing this page disconnects; use Terminate to end the session.</p>
    <button type="button" onClick={()=>act(signOut)}>Sign out / サインアウト</button>
    <p>{context ? `${context.Target} · ${context.Region}` : 'Checking participant authority…'} · {phase}</p>
    {error&&<p role="alert">{error}</p>}
    <button type="button" disabled={client.current?.disposed||!context||phase!=='idle'} onClick={()=>act(connection=>connection.start(context.Target))}>Start / 開始</button>{' '}
    <button type="button" disabled={client.current?.disposed||!client.current?.sessionId||!['disconnected','unknown'].includes(phase)} onClick={()=>act(connection=>connection.resume())}>Resume / 再接続</button>{' '}
    <button type="button" disabled={client.current?.disposed||!client.current?.sessionId||phase==='terminated'} onClick={()=>act(connection=>connection.terminate())}>Terminate / 終了</button>
    <TerminalScreen ref={screen} label="Terminal / ターミナル" height="max(320px, calc(100dvh - 360px))"
      onInput={text=>act(connection=>{if(connection.phase==='open')connection.input(text);})}
      onResize={resize}/>
  </main>;
}
