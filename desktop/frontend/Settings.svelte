<script lang="ts">
 import {Window,Events} from '/wails/runtime.js'
 import {onMount} from 'svelte'
 import Icon from './Icon.svelte'
 import {call,currentStatus,radioMode,errorMessage,type Model} from './model'
 let {model,initialPage,refresh}:{model:Model,initialPage:string,refresh:()=>Promise<void>}=$props()
 let busy=$state(false),openingServices=$state(false),result=$state(''),confirmAlwaysAllow=$state(false)
 let sending=$derived(model.Working),page=$state('privacy')
 let current=$derived(currentStatus(model)),mode=$derived(radioMode(model.Radio))
 const pages=[['privacy','接收与可见性','shield'],['wifi','同 Wi-Fi','wifi'],['bluetooth','蓝牙直连','bt']] as const
 function navigate(key:unknown){
  if(typeof key!=='string'||!pages.some(p=>p[0]===key))return
  page=key; confirmAlwaysAllow=false; result=''
 }
 function fail(e:unknown){result=errorMessage(e)}
 async function act(name:string){
  try{await call(name);await refresh()}catch(e){fail(e)}
 }
 let radio=$derived(model?.Radio),conflict=$derived(!!model?.Check.Conflicts?.length)
 const hints:Record<string,string>={
  auto:'优先调用匹配的 Intel 或 Realtek 增强组件。遇到服务冲突或启动失败时改用 Windows 广播。',
  'winrt-compat':'仅使用系统接口，尽量广播完整设备信息。资源不足时尝试 Windows 标准广播。',
  'winrt-compact':'查找时只广播电脑简称。发送前临时切到 Windows 兼容或标准广播，结束后恢复精简广播。',
  winrt:'使用系统基础广播。部分手机可能看不到这台电脑。',
  'intel-ioctl':'使用本机 Intel 驱动提供的多广播接口。',
  'realtek-dll':'使用本机已安装的 Realtek 组件。启动时会检查驱动是否支持多广播。'
 }
 const names:Record<string,string>={identity_ext:'设备名称',identity_legacy:'设备简称',correlation_ext:'设备关联',correlation_legacy:'设备关联',legacyHash_legacy:'设备识别',summary_legacy:'设备摘要'}
 const scans:Record<string,string>={ActiveExtended:'主动扫描 · 扩展',Active:'主动扫描',Passive:'被动扫描',Retrying:'正在自动重试',Stopped:'已停止'}
 let visibility=$derived(model?.Limited?'known':model?.Invisible?'hidden':'all')
 async function setVisibility(value:string){
  busy=true; result=''
  try{await call('SetVisibility',value);result=value==='clear'?'本次直连记录已清空':'已更新可见性'}
  catch(e){result=e instanceof Error?e.message:String(e)}
  finally{await refresh();busy=false}
 }
 async function setAlwaysAllow(enabled:boolean){
  busy=true;result=''
  try{await call('SetAlwaysAllow',enabled);confirmAlwaysAllow=false}
  catch(e){result=e instanceof Error?e.message:String(e)}
  finally{await refresh();busy=false}
 }
 let networks=$state<{Name:string,Address:string,Prefix:number}[]>([]),adapters=$state<string[]>([])
 async function listNetworks(){
  try{
   networks=await call<typeof networks>('LANNetworks')??[]
   adapters=model?.LAN?networks.filter(n=>model?.LANAdapters?.includes(n.Name)).map(n=>n.Name):networks.filter(n=>/^(wlan|wi-fi|无线局域网)$/i.test(n.Name)).slice(0,1).map(n=>n.Name)
  }catch(e){fail(e)}
 }
 async function switchLAN(names:string[]){
  busy=true;result=''
  try{
   await call('SetLANNetworks',[...names])
   result=names.length?'已打开同 Wi-Fi 分享，等待附近设备':'已恢复蓝牙直连'
  }catch(e){result=e instanceof Error?e.message:String(e)}
  finally{await refresh();busy=false}
 }
 let selection=$state('winrt')
 onMount(()=>{
  navigate(initialPage)
  result=''
  confirmAlwaysAllow=false
  const saved=model?.Preference
  selection=!saved||saved==='intel-ioctl'&&!radio?.intel_ioctl_available||saved==='realtek-dll'&&!radio?.realtek_available?'winrt-compat':saved
  listNetworks()
  if(!sending)configure('',true)
  return Events.On('settings-page',e=>navigate(e.data))
 })
 async function openServices(){
  if(openingServices)return
  openingServices=true
  try{await act('OpenServices')}finally{openingServices=false}
 }
 async function configure(mode:string,quiet=false){
  busy=true;result=''
  try{
   if(mode)await call('SetDiscovery',mode)
   else await call('Recheck')
   result=mode?'已应用并记住选择':quiet?'':'已重新检测'
  }catch(e){result=e instanceof Error?e.message:String(e)}
  finally{await refresh();busy=false}
 }

</script>
<svelte:window onkeydown={e=>{
 if(e.key==='Escape'&&!busy){
  if(confirmAlwaysAllow)confirmAlwaysAllow=false
  else Window.Close()
 }
}}/>
<div class="panel" class:mica={model.Mica}>
 <h1><Icon k="gear" w={20}/>发现设置</h1>
 <nav aria-label="发现设置">
  {#each pages as [id,label,glyph]}
   <button class:on={page===id} aria-pressed={page===id} onclick={()=>navigate(id)}><Icon k={glyph} w={16}/>{label}</button>
  {/each}
 </nav>
 <div class="panelbody">
  {#key page}
   {#if model?.Issue}<div class="warning"><b>最近一次异常</b><div class="reason">{model.Issue}</div><button onclick={()=>act('ClearIssue')}>清除记录</button></div>{/if}
  {#if page==='privacy'}
   <section class="group">
   <div class="choice">
    <b>始终允许接收</b>
    <button class="toggle" role="switch" aria-label="始终允许接收" aria-checked={!!model.AlwaysAllow} disabled={busy||!model.Ready||confirmAlwaysAllow} onclick={()=>model.AlwaysAllow?setAlwaysAllow(false):confirmAlwaysAllow=true}></button>
   </div>
   <p>{model?.AlwaysAllow?'已开启。蓝牙直连和同 Wi-Fi 的收件请求将自动同意。':'已关闭。每次收到分享请求时都会询问。'}</p>
   {#if confirmAlwaysAllow}
    <div class="warning" role="group" aria-label="自动接收风险">
     <b>开启后可能收到陌生设备发来的内容</b>
     <p>能向本机发起分享的设备可直接发送文件或文字。文件会直接保存到接收文件夹，可能占用大量磁盘空间，也可能包含恶意内容。托盘运行和重启后仍会自动接收。</p>
     <div class="line"><button disabled={busy} onclick={()=>confirmAlwaysAllow=false}>取消</button><button class="primary" disabled={busy} onclick={()=>setAlwaysAllow(true)}>了解风险，开启</button></div>
    </div>
   {/if}
   </section>
   <section class="group">
   {#if !model?.LAN}
    <div class="choice">
     <label for="visibility">谁能发现我</label>
     <select id="visibility" value={visibility} disabled={busy||sending} onchange={e=>{const v=e.currentTarget.value;e.currentTarget.value=visibility;setVisibility(v)}}>
      <option value="all">所有人可发现</option>
      <option value="known" disabled={!radio?.intel_ioctl_available||!model?.KnownSenders||conflict}>仅分享过的设备（Intel 实验）</option>
      <option value="hidden">不可发现</option>
     </select>
    </div>
    <p>{radio?.stop_unconfirmed?'未能确认停播，请重试关闭广播。若仍失败，请从托盘退出 HShare。':model?.Limited?'已停止名称广播，仍发送可被扫描的关联信息。仅处理记录内公钥的直连请求。陌生手机能否搜到尚待验证。':model?.Invisible?'已关闭 HShare 发现广播，仍可搜索附近设备。恢复公开发现后可切换分享方式。':'公开显示设备信息。'}</p>
    {#if radio?.stop_unconfirmed}<button disabled={busy||sending} onclick={()=>setVisibility('hidden')}>重试关闭广播</button>{/if}
    <div class="line"><small>本次成功发来文件的直连设备 · {model?.KnownSenders||0}</small>
     <button disabled={busy||sending||!model?.KnownSenders} onclick={()=>setVisibility('clear')}>清空记录</button></div>
    <details><summary>仅分享过的设备</summary><p>实验档需 Intel 增强。先让手机通过直连发来一个文件，同 Wi-Fi 记录不通用。实验档清空记录或重启后自动隐藏。</p></details>
    {#if radio?.scan_status}<p>蓝牙查找 · {scans[radio.scan_status]||radio.scan_status} {radio.scan_error||''}</p>{/if}
   {:else}
    <b>谁能发现我</b>
    <p>同 Wi-Fi 分享会向所选局域网公开设备名称。切回蓝牙直连后可更改可见性。</p>
    <button onclick={()=>navigate('wifi')}>管理同 Wi-Fi 分享</button>
   {/if}
   </section>
  {:else if page==='wifi'}
   <section class="group">
   <div class="choice">
    <b>华为分享 · 同 Wi-Fi</b>
    <button class="flat square" title="刷新网卡列表" aria-label="刷新网卡列表" onclick={listNetworks} disabled={busy||sending}><Icon k={'refresh'} w={16}/></button>
   </div>
   <div class="adapters">
    {#each networks as net (net.Name)}
     <label>
      <input type="checkbox" bind:group={adapters} value={net.Name} disabled={busy||sending}/>
      <span>{net.Name}</span><small>{net.Address}</small>
     </label>
    {:else}<p>没有可用的私有 IPv4 网络</p>{/each}
   </div>
   <p>仅勾选可信网卡。换网后，所选网卡会自动恢复广播。</p>
   <p>部分手机会显示 Mac 图标，请按设备名称识别。</p>
   <div class="line">
    {#if model?.LAN}<button disabled={busy||sending} onclick={()=>switchLAN([])}>切回蓝牙直连</button>{:else}<small>无需 Intel 增强</small>{/if}
    <button class="primary" disabled={busy||sending||!adapters.length||model?.Invisible} onclick={()=>switchLAN(adapters)}>{model?.LAN?'应用所选网卡':'开启同 Wi-Fi 分享'}</button>
   </div>
   {#if model?.LAN}
    <p>设备名　{model.LANName}</p><p>所选网卡　{model.LAN}</p><p>监听地址　{model.LANFailed?'已断开':model.LANAddresses?.join('、')||'等待网络恢复'}</p>
    <p>手机上打开华为分享并设为所有人可见。若一直找不到设备，检查路由器的访客隔离及 Windows 防火墙的专用网络权限。</p>
    <p class="diagnosis">内置 NekoDrop 华为分享 · GPL-3.0 · HShare 0.1.11</p>
   {/if}
   {#if model.Invisible}<p class="warning">请先在「接收与可见性」选择所有人可发现。</p>{/if}
   </section>
  {:else if model.LAN}
   <section class="group"><b>蓝牙直连已暂停</b><p>当前正在使用同 Wi-Fi 分享。切回蓝牙直连后可调整广播方式。</p>
    <button class="primary" disabled={busy||sending} onclick={()=>switchLAN([])}>切回蓝牙直连</button>
   </section>
  {:else}
   <section class="group">
   {#if conflict}
    <div class="warning"><b>其他服务可能正在使用手机分享</b>
     <p class="reason">{model?.Check.Conflicts.join('\n')}</p>
     <p>先从托盘退出厂商管家。若这些服务还在运行，打开 Windows 服务，找到对应名称，右键选择“停止”。使用完毕后可在原处重新启动。</p>
     <button disabled={openingServices} onclick={openServices}>{openingServices?'正在打开…':'打开 Windows 服务'}</button>
    <p>Windows 可能会请求管理员授权。HShare 不会自动停止服务。</p>
    </div>
   {/if}
   <div class="choice">
    <label for="broadcast">手机发现电脑</label>
    <select id="broadcast" bind:value={selection} disabled={busy||sending}>
     <option value="auto">自动选择（含增强）</option>
     {#if radio?.intel_ioctl_available}<option value="intel-ioctl">Intel 增强</option>{/if}
     <option value="winrt-compat">Windows 兼容（实验）</option>
     <option value="winrt-compact">精简广播（实验）</option>
     <option value="winrt">Windows 标准</option>
     {#if radio?.realtek_available}<option value="realtek-dll">Realtek 增强</option>{/if}
    </select>
   </div>
   <p>{model?.Invisible?'请先切回所有人可发现，再更改广播方式。':hints[selection]}</p>
   <div class="line"><small>当前 · {model?.Preference==='auto'?'自动 / ':''}{current}</small><button class="primary" disabled={busy||sending||model?.Invisible||!selection||(conflict&&['intel-ioctl','realtek-dll'].includes(selection))} onclick={()=>configure(selection)}>{selection===model?.Preference?'重新启用':'应用'}</button></div>
   {#if radio?.gatt_error}<p class="warning">{radio.gatt_error}</p>{/if}
   {#if radio?.discovery_note}<p>发现方式已调整，详见诊断信息。</p>{/if}
   {#if radio?.gatt_status==='StartedWithoutAllAdvertisementData'}<p class="warning">系统未能广播全部数据，手机可能无法识别电脑。</p>{/if}
   {#if mode==='winrt-compat'&&!Object.values(radio?.supplemental??{}).some(status=>status.startsWith('Started('))}
    <p class="warning">未启动附加广播，当前仅使用基础广播和局域网发现。</p>
   {/if}
   <details>
    <summary>手机找不到电脑？</summary>
    <p>两端开启 Wi-Fi 和蓝牙。手机解锁后打开分享面板，选择所有人可见。若使用标准广播，尝试切换到兼容模式或可用的增强模式。</p>
    {#if !conflict}<p>未发现已知分享服务进程。{model?.Check.Trays?.length?'检测到管家组件，如仍有问题可从托盘退出管家。':''}</p>{/if}
    {#if model?.Check.Warning}<p>{model.Check.Warning}</p>{/if}
    <button disabled={openingServices} onclick={openServices}>{openingServices?'正在打开…':'打开 Windows 服务'}</button>
    <p>Windows 可能会请求管理员授权。HShare 不会自动停止服务。</p>
   </details>
   <details>
    <summary>诊断信息</summary>
    <div class="diagnosis">
     <div>蓝牙　{radio?.radio_name||radio?.radio_vendor||'未识别默认设备'}</div>
     {#if radio?.radio_driver}<div>驱动　{radio.radio_driver} · {radio.radio_hardware}</div>{/if}
     <div>接收服务　{radio?.gatt_status==='Registered'?'已注册 · 驱动广播':radio?.gatt_status||'未就绪'}</div>
     <div>主广播　{radio?.slots?radio.slots+' 路':radio?.publish_status||'未启动'}</div>
     <div>外设角色　{radio?.peripheral_supported?'支持':'未检测到'}　扩展广播　{radio?.ext_adv_supported?'支持':'未检测到'}</div>
     <div>Intel　{radio?.intel_ioctl_available?radio.intel_ioctl_vendor+' · API '+radio.intel_api_ver:'无多广播接口'}</div>
     <div>Realtek　{radio?.realtek_available?'设备与组件匹配，需启动验证':radio?.realtek_dll_available?'组件已安装，默认蓝牙未匹配':'未找到组件'}</div>
     <div>自定义扫描响应　{radio?.slots?'已通过增强接口提交':'系统接口未开放'}</div>
     {#if radio?.discovery_note}<div>选择记录　{radio.discovery_note}</div>{/if}
     {#if mode==="winrt-compat"}<div>附加广播启动结果</div>{/if}
     {#each Object.entries(radio?.supplemental??{}) as [name,status]}
      <div>{names[name]??name} · {name.endsWith('_ext')?'扩展':'传统'}　{status}</div>
     {/each}
     {#if model?.Stage}<div>最近进度　{model.Stage}</div>{/if}
     <div>广播启动仅代表系统已接受，请在手机分享面板确认电脑是否可见。</div>
     <div>HShare 0.1.11</div>
    </div>
   </details>
   </section>
  {/if}
  {/key}
 </div>
 {#if busy||result}<div class="feedback" role="status">{busy?'正在处理…':result}</div>{/if}
 <footer><button disabled={busy||sending} onclick={()=>{listNetworks();configure('')}}>重新检测</button><button class="primary" onclick={()=>Window.Close()}>完成</button></footer>
</div>
