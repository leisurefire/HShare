<script lang="ts">
 import Files from './Files.svelte'
 import {onMount} from 'svelte'
 import {Events} from '/wails/runtime.js'
 import Profile from './Profile.svelte'
 import Settings from './Settings.svelte'
 import Icon from './Icon.svelte'
 import inbox from '../folder.png'
 import logo from '../icon.png'
 import {call,currentStatus,radioMode,errorMessage,type Model} from './model'
 const panel=new URLSearchParams(location.search).get('panel')
 let model=$state<Model>(), target=$state(''), text=$state(''), writing=$state(false), sending=$state(false), problem=$state(''), notice=$state('')
 let radio=$derived(model?.Radio),conflict=$derived(!!model?.Check.Conflicts?.length)
 let busy=$derived(!!model?.Working),scanning=$state(false)
 let mode=$derived(radioMode(radio)),current=$derived(currentStatus(model))
 function openPanel(page:string){act('OpenPanel',page)}
 async function scan(){
  scanning=true
  try{await Promise.all([act('DiscoverNow'),new Promise(r=>setTimeout(r,900))])}
  finally{scanning=false}
 }
 async function copyMessage(){
  try{await navigator.clipboard.writeText(model?.Message||'');notice='已复制';clearTimeout(timer);timer=setTimeout(()=>notice='',2000)}
  catch{fail('复制失败，请选中文字后按 Ctrl+C')}
 }
 function keys(e:KeyboardEvent){
  if(panel||request||model?.Message)return
  if(sending||busy||e.repeat)return
  if((e.ctrlKey||e.metaKey)&&e.key.toLowerCase()==='o'){e.preventDefault();writing=false;act(e.shiftKey?'ChooseFolder':'Choose')}
  if((e.ctrlKey||e.metaKey)&&e.key==='Enter'){e.preventDefault();if(writing?text.trim():files.length)send()}
 }
 let files=$derived(model?.Files??[]), peers=$derived(model?.Peers??[]), tasks=$derived((model?.Tasks??[]).slice().reverse())
 let active=$derived(peers.find(p=>p.Key===target)), request=$derived(model?.Requests?.[0])
 let folders=$derived(files.filter(f=>f.Directory).length)
 let total=$derived(files.reduce((n,f)=>n+f.Size,0))
 const states:Record<string,string>={done:'已完成',running:'传输中',accepted:'已接受',pending:'等待确认',rejected:'已拒绝',error:'失败',canceled:'已取消'}
 function fail(e:unknown){problem=errorMessage(e)}
 let seq=0
 async function refresh(){
  const id=++seq
  try{const data=await call<Model>('Snapshot'); if(id!==seq)return
   if(data.LAN!==model?.LAN){target='';writing=false}
   model=data
   if(target&&!data.Peers?.some(p=>p.Key===target)){
    const same=data.Peers?.filter(p=>p.bleSummary&&'ble:'+p.bleSummary===target)
    target=same?.length===1?same[0].Key:''
   }
  }catch(e){fail(e)}
 }
 async function act(name:string,...args:unknown[]){
  problem=''
  try{await call(name,...args);await refresh()}catch(e){fail(e)}
 }
 let timer:ReturnType<typeof setTimeout>
 async function send(){
  if(!active||active.Waiting||sending||busy)return
  sending=true;problem='';notice=''
  try{await call('Send',target,writing,text);if(writing)text='';notice='发送完成';clearTimeout(timer);timer=setTimeout(()=>notice='',2600)}
  catch(e){fail(e)}finally{sending=false;await refresh()}
 }
 onMount(()=>{
  const clean=Events.On('refresh',refresh)
  refresh()
  if(panel)return clean
  const dropped=Events.On('files-added',()=>{writing=false;refresh()})
  const err=Events.On('problem',e=>fail(e.data))
  return ()=>{dropped();clean();err();clearTimeout(timer)}
 })
 function size(n:number){return n>=1073741824?(n/1073741824).toFixed(2)+' GB':n>=1048576?(n/1048576).toFixed(1)+' MB':n>=1024?(n/1024).toFixed(1)+' KB':n+' B'}
</script>
<svelte:window onkeydown={keys}/>
{#if panel}
 {#if model}
  {#if panel==='profile'}<Profile {model}/>{:else}<Settings {model} initialPage={panel} {refresh}/>{/if}
 {:else}<div class="panel">正在加载…</div>{/if}
{:else}
<div class="shell" class:mica={model?.Mica} inert={!!request||!!model?.Message}>
 <header>
  <div class="brand"><img src={logo} draggable="false" width="29" height="29" alt=""/>HShare</div>
   <nav class="modes" aria-label="发送内容">
    <button class="pivot" class:on={!writing} aria-pressed={!writing} onclick={()=>writing=false} disabled={sending}><Icon k="file" w={17}/>文件</button>
    <button class="pivot" class:on={writing} aria-pressed={writing} onclick={()=>writing=true} disabled={sending||!!model?.LAN} title={model?.LAN?'同 Wi-Fi 模式支持文件传输':'文字'}><Icon k="text" w={17}/>文字</button>
   </nav>
 </header>
 <aside>
  <button class="local flat" title="编辑本机资料和接收目录" aria-label="编辑本机资料和接收目录" disabled={!model?.Ready||busy||sending} onclick={()=>openPanel('profile')}>
   <span class="computer"><Icon k="pc" w={24}/></span>
   <span class="detail"><b title={model?.LANName||model?.Name}>{model?.LANName||model?.Name||'本机'}</b><small><i class:online={model?.Ready&&!model.LANFailed&&!model.LANWaiting}></i>{model?.Invisible||model?.LAN?current:model?.Ready?(model?.Alias||'本机')+' · 在线':model?.Failure?'启动失败':'正在启动…'}</small></span>
   <Icon k="arrow" w={14}/>
  </button>
  <div class="label">附近设备 <small>{peers.length||''}</small>
   <button class="flat square" title="重新搜索" aria-label="重新搜索" class:spin={scanning} disabled={!model?.Ready||busy||scanning||sending} onclick={scan}><Icon k="refresh" w={16}/></button>
  </div>
  <div class="devices">
   {#each peers as p (p.Key)}
    <button class="device flat" aria-pressed={target===p.Key} class:selected={target===p.Key} disabled={sending} onclick={()=>target=p.Key}>
     <Icon k={p.deviceType===3?'pc':'phone'} w={22}/>
     <span class="detail"><b title={p.nickname||p.summary}>{p.nickname||p.summary}</b><small title={p.Local?'通过本机 '+p.Local:''}>{p.Waiting?'等待开启手机分享':p.bleAddr?'蓝牙':p.Uncertain?'接收状态待确认':p.Local?'局域网 · 可接收':'局域网'}</small></span>
     {#if p.Key===target}<span class="chosen"><Icon k="tick" w={13}/></span>{/if}
    </button>
   {:else}
    <div class="search"><div class="radar"><span><Icon k="phone" w={26}/></span></div>
     <b>{model?.Failure?'启动失败':!model?.Ready?'正在启动…':model?.LANFailed?'局域网已断开':model?.LANWaiting?'等待网络恢复':scanning?'重新搜索中…':'正在查找设备'}</b>
     <p>{model?.Failure?'请退出后重新打开 HShare。':!model?.Ready?'':model?.LANFailed?'请在发现设置重新应用所选网卡。':model?.LANWaiting?'所选网卡暂不可用，连接恢复后会自动搜索。':model?.LAN?'两端连接同一局域网，在手机开启华为分享并选择所有人可见。':'在手机上开启分享并保持亮屏，或使用同一 Wi-Fi。'}</p>
     {#if model?.Check.Windows}<button onclick={()=>openPanel(model?.Invisible?'privacy':'wifi')}>{model.LAN||model.Invisible?'发现设置':'同 Wi-Fi 分享'}</button>{/if}
    </div>
   {/each}
  </div>
  {#if model?.Check.Windows}
   {#if model.Issue||!model.LAN&&(conflict||!model.Bluetooth||radio?.gatt_error||radio?.scan_status==='Retrying')}
    <button class="attention flat" onclick={()=>openPanel(model?.LAN?'wifi':'bluetooth')}><Icon k="info" w={16}/><span>{model.Issue?'查看最近的异常':conflict?'检查分享服务':'检查蓝牙状态'}</span></button>
   {/if}
   <button class="settings flat" onclick={()=>openPanel('privacy')}>
    <Icon k="gear" w={20}/><span class="detail"><b>发现设置</b><small>{current}</small>{#if model.AlwaysAllow}<small class="bad">始终允许接收已开启</small>{/if}</span><Icon k="arrow" w={15}/>
   </button>
  {/if}
 </aside>
 <main>
  <div class="compose">
  <section class="editor" data-file-drop-target="true">
   {#if writing}
    <textarea aria-label="要发送的文字" placeholder="输入或粘贴文字…" bind:value={text} maxlength="16000" disabled={sending}></textarea>
   {:else if !files.length}
    <div class="drop">
     <button class="drop-area" aria-label="点击选择文件" tabindex="-1" onclick={()=>act('Choose')} disabled={sending}></button>
     <Files/>
     <strong>拖放文件或文件夹到这里</strong>
     <div class="pickers">
      <button class="primary" title="Ctrl+O" onclick={()=>act('Choose')} disabled={sending}><Icon k="add" w={17}/>选择文件</button>
      <button title="Ctrl+Shift+O" onclick={()=>act('ChooseFolder')} disabled={sending}><Icon k="folder" w={17}/>选择文件夹</button>
     </div>
     <small>发送时，每个文件夹会自动打包为一个 ZIP</small>
    </div>
   {:else}
    <div class="filebar"><b>{files.length} 项</b><small>{folders?folders+' 个文件夹':size(total)}</small>
     <button class="flat" disabled={sending} onclick={()=>act('Choose')}><Icon k="add" w={16}/>文件</button>
     <button class="flat" disabled={sending} onclick={()=>act('ChooseFolder')}><Icon k="folder" w={16}/>文件夹</button>
     <button class="flat" disabled={sending} onclick={()=>act('ClearFiles')}>清空</button>
    </div>
    <div class="list">
     {#each files as f (f.ID)}
      <div class="row"><Icon k={f.Directory?'folder':'file'} w={20}/><span class="detail"><b title={f.Name}>{f.Name}</b></span><small>{f.Directory?'发送为 ZIP':size(f.Size)}</small>
       <button class="flat square" aria-label={'移除 '+f.Name} title="移除" disabled={sending} onclick={()=>act('Remove',f.ID)}><Icon k="x" w={16}/></button>
      </div>
     {/each}
    </div>
   {/if}
  </section>
  <div class="actions">
   <span class="target">{#if active?.Waiting}请先开启手机分享{:else if active}发送给 <b>{active.nickname||active.summary}</b>{:else}选择左侧设备后即可发送{/if}</span>
   {#if active?.Uncertain&&!sending}<small>请确认手机已开启分享</small>{/if}
   {#if active?.bleAddr&&mode==='winrt-compact'&&!model?.Invisible&&!model?.LAN&&!sending}<small>发送时临时切换广播</small>{/if}
   {#if writing}<small>{text.length} / 16000</small>{/if}
   <button class="primary" title="Ctrl+Enter" disabled={!active||active.Waiting||busy||sending||(writing?!text.trim():!files.length)} onclick={send}><Icon k="send" w={16}/>{model?.Packing?'打包中…':sending?'发送中…':'发送'}</button>
  </div>
  </div>
  <div class="history-title"><h2>传输记录 {#if tasks.length}<small>{tasks.length}</small>{/if}</h2>
   <button class="flat folder" title={model?.Folder} disabled={!model?.Ready} onclick={()=>act('OpenFolder')}><img src={inbox} width="22" height="22" alt=""/>接收文件夹</button>
  </div>
  <section class="history">
   {#each tasks as t (t.id)}
    <div class="task">
     <span class="badge" class:received={t.direction==='recv'}><Icon k={t.direction==='recv'?'down':'up'} w={17}/></span>
     <span class="detail"><b title={t.files?.join('、')}>{t.kind==='text'?'文字消息':t.files?.join('、')||'文件'}</b>
      <small>{t.direction==='recv'?'来自':'发给'} {t.peerName} · {new Date(t.started).toLocaleTimeString('zh-CN',{hour:'2-digit',minute:'2-digit'})}{t.bytes?' · '+size(t.bytes):''}</small>
      {#if t.error}<small class="bad" title={t.error}>{t.error}</small>{/if}
      {#if t.sha256}<small class:ok={t.contentMatch} title={t.sha256} style="user-select:text">{t.contentMatch?'收发文件 SHA-256 一致':'SHA-256'} · {t.sha256.slice(0,16)}…</small>{/if}
     </span>
     {#if t.state==='running'&&t.bytes}<progress value={t.done} max={t.bytes}></progress>{/if}
     <small class:ok={t.state==='done'} class:bad={!!t.error}>{states[t.state]??t.state}</small>
    </div>
   {:else}
    <div class="empty"><Icon k="history" w={24}/> 还没有传输记录</div>
   {/each}
  </section>
 </main>
</div>
{#if request}
 <div class="veil"><div class="modal" role="dialog" aria-modal="true" aria-label="接收请求">
  <h2>接收 {request.Peer||'附近设备'} 发来的{request.Kind==='text'?'文字':'文件'}？</h2>
  {#if request.Files?.length}<p class="message">{request.Files.join('、')} · {size(request.Size)}</p>{/if}
  {#if request.ID.startsWith('hr:')}<p>来自局域网。请核对发送设备和文件数量，仅接收你正在等待的文件。</p>{/if}
  <footer><button onclick={()=>act('Decide',request.ID,false)}>拒绝</button><button class="primary" onclick={()=>act('Decide',request.ID,true)}>接收</button></footer>
 </div></div>
{:else if model?.Message}
 <div class="veil"><div class="modal" role="dialog" aria-modal="true" aria-label="收到文字">
  <h2>收到文字</h2><p class="message">{model.Message}</p>
  <footer><button onclick={()=>act('Dismiss')}>关闭</button><button class="primary" onclick={copyMessage}>复制文字</button></footer>
 </div></div>
{/if}
{/if}
{#if problem||notice||model?.Failure}
 <div class="toast" role="status">{problem||notice||model?.Failure}<button class="flat square" aria-label="关闭提示" onclick={()=>{problem='';notice='';if(model)model.Failure=''}}><Icon k="x"/></button></div>
{/if}
