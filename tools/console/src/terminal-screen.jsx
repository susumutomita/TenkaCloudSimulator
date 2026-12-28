import React, {useEffect, useImperativeHandle, useRef, useState} from 'react';
import Box from '@cloudscape-design/components/box';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Toggle from '@cloudscape-design/components/toggle';
import {Terminal} from '@xterm/xterm';
import {FitAddon} from '@xterm/addon-fit';
import '@xterm/xterm/css/xterm.css';
import {useLocale} from './i18n.jsx';

// TerminalScreen draws a terminal and reads the keyboard. ref.current has:
//   write(bytes, earlier)  earlier: an answer to the program that wrote it was given long ago
//   clear(), focus(), size()
export default function TerminalScreen({ref,label,height,notice,onInput,onResize}) {
  const {t}=useLocale();
  const place=useRef(null),terminal=useRef(null),earlierWrites=useRef(0),tabMoves=useRef(false),handlers=useRef({});
  const [tabs,setTabs]=useState(false),[spoken,setSpoken]=useState(false);
  handlers.current={onInput,onResize};
  function moveWithTab(value){tabMoves.current=value;setTabs(value);}
  useEffect(()=>{
    const screen=new Terminal({cursorBlink:true,fontSize:14,scrollback:5000,minimumContrastRatio:4.5,
      fontFamily:'Menlo, Consolas, "DejaVu Sans Mono", "Noto Sans Mono CJK JP", monospace',theme:{background:'#0f1b2a',foreground:'#e9ebed'}});
    const fit=new FitAddon();
    screen.loadAddon(fit);
    screen.open(place.current);
    const control=event=>event.ctrlKey&&!event.altKey&&!event.metaKey&&!event.shiftKey?event.key.toLowerCase():'';
    // false leaves the key to the browser.
    screen.attachCustomKeyEventHandler(event=>{
      if(control(event)==='m'){
        if(event.type==='keydown'){event.preventDefault();moveWithTab(!tabMoves.current);}
        return false;
      }
      if(event.key==='Tab'&&tabMoves.current)return false;
      return !(control(event)==='v'||control(event)==='c'&&screen.hasSelection());
    });
    screen.onData(data=>{if(!earlierWrites.current)handlers.current.onInput(data);});
    screen.onBinary(data=>handlers.current.onInput(Uint8Array.from(data,char=>char.charCodeAt(0)))); // the mouse, in its old form
    screen.onResize(({rows,cols})=>handlers.current.onResize(rows,cols));
    const resize=()=>{
      const size=fit.proposeDimensions();
      if(size?.rows>0&&size.cols>0)screen.resize(Math.min(size.cols,500),Math.min(size.rows,300));
    };
    const observer=new ResizeObserver(resize);
    observer.observe(place.current);
    resize();
    terminal.current=screen;
    return()=>{terminal.current=null;observer.disconnect();screen.dispose();};
  },[]);
  useEffect(()=>{terminal.current.options.screenReaderMode=spoken;},[spoken]);
  const name=label+t('. Ctrl+M lets the Tab key leave it.','。Ctrl+M を押すと Tab キーで外に出られます。');
  useEffect(()=>{place.current.querySelector('textarea')?.setAttribute('aria-label',name);},[name]);
  useImperativeHandle(ref,()=>({
    write(bytes,earlier=false){
      if(earlier)earlierWrites.current++;
      terminal.current?.write(bytes,earlier?()=>{earlierWrites.current--;}:undefined);
    },
    clear(){terminal.current?.reset();},
    focus(){terminal.current?.focus();},
    size(){return {rows:terminal.current?.rows??24,cols:terminal.current?.cols??80};},
  }),[]);
  return <SpaceBetween size="xs">
    <div className="terminal-screen" role="group" aria-label={label} style={{height}}><div className="terminal-screen-place" ref={place}/>{notice&&<p role="status">{notice}</p>}</div>
    <SpaceBetween direction="horizontal" size="l">
      <Toggle checked={tabs} onChange={({detail})=>moveWithTab(detail.checked)}>{t('Tab key moves the focus (Ctrl+M)','Tab キーでフォーカスを移動 (Ctrl+M)')}</Toggle>
      <Toggle checked={spoken} onChange={({detail})=>setSpoken(detail.checked)}>{t('Screen reader','スクリーンリーダー')}</Toggle>
      <Box color="text-body-secondary" fontSize="body-s">{t('Copy a selection with Ctrl+C or ⌘C, and paste with Ctrl+V or ⌘V.','選択した文字は Ctrl+C か ⌘C でコピーし、Ctrl+V か ⌘V で貼り付けます。')}</Box>
    </SpaceBetween>
  </SpaceBetween>;
}
