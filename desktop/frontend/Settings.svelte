<script lang="ts">
 import {tr,separator} from './i18n'
 import {Window,Events} from './runtime'
 import {onMount} from 'svelte'
 import Icon from './Icon.svelte'
 import {version} from './package.json'
 import {call,labels,currentStatus,radioMode,errorMessage,type Model} from './model'
 let {model,initialPage,refresh}:{model:Model,initialPage:string,refresh:()=>Promise<void>}=$props()
 let busy=$state(false),openingServices=$state(false),result=$state(''),confirmAlwaysAllow=$state(false)
 let sending=$derived(model.Working),page=$state('sharing'),lanSelected=$state(false)
 let current=$derived(currentStatus(model)),mode=$derived(radioMode(model.Radio))
 const pages=[['sharing',tr('分享方式'),'direct'],['privacy',tr('接收与可见性'),'shield']] as const
 const methods=[
  {lan:false,icon:'direct',title:tr('WLAN 直连'),hint:tr('文件和文字')},
  {lan:true,icon:'wifi',title:tr('同 WLAN'),hint:tr('仅文件')}
 ] as const
 function navigate(key:unknown){
  if(typeof key!=='string'||!pages.some(p=>p[0]===key))return
  page=key; lanSelected=!!model.LAN; confirmAlwaysAllow=false; result=''
 }
 function fail(e:unknown){result=errorMessage(e)}
 async function act(name:string){
  try{await call(name);await refresh()}catch(e){fail(e)}
 }
 let radio=$derived(model?.Radio),conflict=$derived(!!model?.Check.Conflicts?.length)
 const hints:Record<string,string>={
  auto:tr('优先尝试与蓝牙适配器匹配的 Intel、Realtek、Qualcomm 或 MediaTek 驱动。Realtek 还可使用配套组件。遇到服务冲突或无法启动时，改用 Windows 广播。'),
  'winrt-compat':tr('使用系统接口广播设备标识，并尝试附加设备名及关联信息。'),
  'winrt-compact':tr('查找时广播电脑简称。发送前会临时切换广播，结束后恢复。'),
  winrt:tr('使用系统基础广播。部分手机可能看不到这台电脑。'),
  'intel-ioctl':tr('使用本机 Intel 驱动提供的多广播接口。'),
  'realtek-ioctl':tr('直接调用本机 Realtek BtFilter 驱动多广播接口，无需厂商 DLL。'),
  'qualcomm-hci':tr('通过 Windows 原生 HCI 接口调用 Qualcomm 多广播指令，无需厂商 DLL。'),
  'mediatek-ioctl':tr('直接调用本机 MediaTek 驱动扩展广播接口，无需厂商 DLL。'),
  'realtek-dll':tr('使用外置目录或本机已安装的 Realtek 组件。启动时会检查驱动是否支持多广播。')
 }
 const enhancedModes:Record<string,keyof Model['Radio']>={
  'intel-ioctl':'intel_ioctl_available','realtek-ioctl':'realtek_ioctl_available',
  'qualcomm-hci':'qualcomm_hci_available','mediatek-ioctl':'mediatek_ioctl_available',
  'realtek-dll':'realtek_available'
 }
 let detected=$derived(Object.keys(enhancedModes).filter(id=>radio?.[enhancedModes[id]]))
 const names:Record<string,string>={identity_ext:tr('设备名称'),identity_legacy:tr('设备简称'),correlation_ext:tr('设备关联'),correlation_legacy:tr('设备关联'),legacyHash_legacy:tr('设备识别'),summary_legacy:tr('设备摘要')}
 const scans:Record<string,string>={ActiveExtended:tr('主动扫描 · 扩展'),Active:tr('主动扫描'),Passive:tr('被动扫描'),Retrying:tr('正在自动重试'),Stopped:tr('已停止')}
 let visibility=$derived(model?.Invisible?'hidden':'all')
 async function setVisibility(value:string){
  busy=true; result=''
  try{await call('SetVisibility',value)}
  catch(e){fail(e)}
  finally{await refresh();busy=false}
 }
 async function setPreference(name:'SetAlwaysAllow'|'SetRespectFullscreen',enabled:boolean){
  busy=true;result=''
  try{await call(name,enabled);if(name==='SetAlwaysAllow')confirmAlwaysAllow=false}
  catch(e){fail(e)}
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
   lanSelected=names.length>0
  }catch(e){fail(e)}
  finally{await refresh();busy=false}
 }
 let switching=$derived(page==='sharing' && lanSelected!==!!model.LAN)
 let requested=$state('')
 let selection=$derived.by(()=>{
  const id=requested||model.Preference
  return ['auto','winrt','winrt-compat','winrt-compact',...detected].includes(id)?id:'winrt-compat'
 })
 let pendingMode=$derived(page==='sharing'&&!lanSelected&&!model.LAN&&requested!==''&&selection!==model.Preference)
 let applying=$state('')
 let failedMode=$state('')
 let blocked=$derived(busy||sending||model.Invisible||!selection||(conflict&&detected.includes(selection)))
 onMount(()=>{
  navigate(initialPage)
  listNetworks()
  if(!sending)configure('',true)
  return Events.On('settings-page',e=>navigate(e.data))
 })
 async function openServices(){
  if(openingServices)return
  openingServices=true
  try{await act('OpenServices')}finally{openingServices=false}
 }
 async function saveStartup(){
  if(!failedMode||busy)return
  busy=true
  try{
   await call('SaveStartupDiscovery',failedMode)
   failedMode='';result=''
  }catch(e){fail(e)}
  finally{await refresh();busy=false}
 }
 async function configure(mode:string,quiet=false){
  if(busy)return
  busy=true;result='';applying=mode;failedMode=''
  try{
   if(mode)await call('SetDiscovery',mode)
   else await call('Recheck')
   result=mode?tr('已应用并记住选择'):quiet?'':tr('已重新检测')
  }catch(e){
   fail(e)
   if(mode.startsWith('winrt'))failedMode=mode
  }
  finally{await refresh();if(mode)requested='';applying='';busy=false}
 }

</script>
<svelte:window onkeydown={e=>{
 if(e.key==='Escape'&&!busy){
  if(confirmAlwaysAllow)confirmAlwaysAllow=false
  else Window.Close()
 }
}}/>
<div class="panel" class:mica={model.Mica}>
 <h1 data-tauri-drag-region><Icon k="gear" w={20}/>{tr('设置')}</h1>
 <nav class:privacy={page==='privacy'} aria-label={tr('设置')}>
  {#each pages as [id,label,glyph]}
   <button disabled={!!applying} class:on={page===id} aria-pressed={page===id} onclick={()=>navigate(id)}><Icon k={glyph} w={16}/>{label}</button>
  {/each}
 </nav>
 {#key page}
 <div class="panelbody" class:privacy={page==='privacy'}>
   {#if model?.Issue&&page==='sharing'}<div class="warning"><b>{tr('最近一次异常')}</b><div class="reason">{errorMessage(model.Issue)}</div><button onclick={()=>act('ClearIssue')}>{tr('清除记录')}</button></div>{/if}
  {#if page==='privacy'}
   <section class="group">
   <div class="choice">
    <b>{tr('始终允许接收')}</b>
    <button class="toggle" role="switch" aria-label={tr('始终允许接收')} aria-checked={!!model.AlwaysAllow} disabled={busy||!model.Ready||confirmAlwaysAllow} onclick={()=>model.AlwaysAllow?setPreference('SetAlwaysAllow',false):confirmAlwaysAllow=true}></button>
   </div>
   <p>{model?.AlwaysAllow?tr('已开启。WLAN 直连和同 WLAN 的收件请求将自动同意。'):tr('已关闭。每次收到分享请求时都会询问。')}</p>
   {#if confirmAlwaysAllow}
    <div class="warning" role="group" aria-label={tr('自动接收风险')}>
     <b>{tr('开启后可能收到陌生设备发来的内容')}</b>
     <p>{tr('能向本机发起分享的设备可直接发送文件或文字。文件会直接保存到接收文件夹，可能占用大量磁盘空间，也可能包含恶意内容。托盘运行和重启后仍会自动接收。')}</p>
     <div class="line"><button disabled={busy} onclick={()=>confirmAlwaysAllow=false}>{tr('取消')}</button><button class="primary" disabled={busy} onclick={()=>setPreference('SetAlwaysAllow',true)}>{tr('了解风险，开启')}</button></div>
    </div>
   {/if}
   </section>
   <section class="group">
    <div class="choice">
     <b>{tr('全屏时不抢占焦点')}</b>
     <button class="toggle" role="switch" aria-label={tr('全屏时不抢占焦点')} aria-describedby="fullscreen-hint"
      aria-checked={model.RespectFullscreen} disabled={busy||!model.Ready}
      onclick={()=>setPreference('SetRespectFullscreen',!model.RespectFullscreen)}></button>
    </div>
    <p id="fullscreen-hint">{model.RespectFullscreen
     ?tr('其他应用全屏时只发系统通知。其余时间，收到分享请求会恢复主窗口并置前。')
     :tr('即使其他应用全屏，收到分享请求也会将主窗口置前。')}
     {tr('收起到托盘后只发通知。')}</p>
   </section>
   <section class="group">
   {#if !model?.LAN}
    <div class="choice">
     <label for="visibility">{tr('谁能发现我')}</label>
     <select id="visibility" value={visibility} disabled={busy||sending} onchange={e=>{const v=e.currentTarget.value;e.currentTarget.value=visibility;setVisibility(v)}}>
      <option value="all">{tr('所有人可发现')}</option>
      <option value="hidden">{tr('不可发现')}</option>
     </select>
    </div>
    <p>{radio?.stop_unconfirmed?tr('未能确认停播，请重试关闭广播。若仍失败，请从托盘退出 HShare。'):model?.Invisible?tr('已关闭 HShare 发现广播，仍可搜索附近设备。恢复公开发现后可切换分享方式。'):tr('公开显示设备信息。')}</p>
    {#if radio?.stop_unconfirmed}<button disabled={busy||sending} onclick={()=>setVisibility('hidden')}>{tr('重试关闭广播')}</button>{/if}
    {#if radio?.scan_status}<p>{tr('蓝牙查找')} · {scans[radio.scan_status]||radio.scan_status} {radio.scan_error||''}</p>{/if}
   {:else}
    <b>{tr('谁能发现我')}</b>
    <p>{tr('同 WLAN 分享会向所选局域网公开设备名称。切回 WLAN 直连后可更改可见性。')}</p>
    <button onclick={()=>navigate('sharing')}>{tr('管理分享方式')}</button>
   {/if}
   </section>
  {:else}
   <div class="methods" role="group" aria-label={tr('分享方式')}>
    {#each methods as method}
     <button class:chosen-method={lanSelected===method.lan} aria-pressed={lanSelected===method.lan} disabled={sending||busy}
      onclick={()=>{lanSelected=method.lan;result=''}}>
      <Icon k={method.icon} w={25}/>
      <span class="detail"><b>{method.title}</b><small>{method.hint}</small></span>
      <span class="radio-dot"></span>
     </button>
    {/each}
   </div>
   <div class="active-method" class:offline={!model.LAN && (model.Invisible||radio?.advertising_ready===false)} role="status"><i></i>{tr('正在使用')} {model.LAN?tr('同 WLAN'):tr('WLAN 直连')} · {model.LAN&&!model.LANWaiting&&!model.LANFailed?model.LAN:current}</div>
   {#key lanSelected}
   {#if lanSelected}
   <section class="group">
   <div class="choice">
    <b>{tr('选择网卡')}</b>
    <button class="flat square" title={tr('刷新网卡列表')} aria-label={tr('刷新网卡列表')} onclick={listNetworks} disabled={busy||sending}><Icon k={'refresh'} w={16}/></button>
   </div>
   {#if model.Invisible}<p class="warning">{tr('请先允许所有人发现这台电脑。')}</p><button onclick={()=>navigate('privacy')}>{tr('接收与可见性')}</button>{/if}
   <div class="adapters">
    {#each networks as net (net.Name)}
     <label>
      <input type="checkbox" bind:group={adapters} value={net.Name} disabled={busy||sending}/>
      <span>{net.Name}</span><small>{net.Address}</small>
     </label>
    {:else}<p>{tr('没有可用的私有 IPv4 网络')}</p>{/each}
   </div>
   <p>{tr('仅选择可信网络。设备名称会在所选网络上公开，重新连接后自动恢复广播。')}</p>
   <p>{tr('手机可能显示 Mac 图标，请按设备名称识别。')}</p>
   <div class="line">
    <small>{tr('设备名称')} · {model.Name}</small>
    {#if model.LAN}
     <button disabled={busy||sending||!adapters.length} onclick={()=>switchLAN(adapters)}>{tr('应用所选网卡')}</button>
    {/if}
   </div>
   {#if model?.LAN}
    <p>{tr('监听地址')} · {model.LANFailed?tr('已断开'):model.LANAddresses?.join(separator)||tr('等待网络恢复')}</p>
    <p>{tr('手机上打开华为分享并设为所有人可见。若一直找不到设备，检查路由器的访客隔离及 Windows 防火墙的专用网络权限。')}</p>
    <p class="diagnosis">NekoDrop · Huawei Share · GPL-3.0 · HShare {version}</p>
   {/if}
   </section>
  {:else if model.LAN}
   <section class="group"><b>{tr('通过蓝牙发现设备')}</b><p>{tr('两端打开蓝牙和 WLAN 即可，无需连接同一个网络。切换后可以调整蓝牙广播方式。')}</p>
   </section>
  {:else}
   <section class="group">
   <p>{tr('发送时优先尝试局域网连接。WLAN 直连可能临时开启热点或连接手机网络，期间 WLAN 可能短暂中断。')}</p>
   {#if conflict}
    <div class="warning"><b>{tr('其他服务可能正在使用手机分享')}</b>
     <p class="reason">{model?.Check.Conflicts.join('\n')}</p>
     <p>{tr('先从托盘退出厂商管家。若服务仍在运行，可在 Windows 服务中右键停止，使用完毕后重新启动。')}</p>
     <button disabled={openingServices} onclick={openServices}>{openingServices?tr('正在打开…'):tr('打开 Windows 服务')}</button>
    <p>{tr('Windows 可能会请求管理员授权。HShare 不会自动停止服务。')}</p>
    </div>
   {/if}
   <div class="choice">
    <label for="broadcast">{tr('蓝牙广播方式')}</label>
    <select id="broadcast" value={selection} onchange={e=>{requested=e.currentTarget.value;result='';failedMode=''}} disabled={busy||sending}>
     <option value="auto">{tr('自动选择（含增强）')}</option>
     {#each detected as id}<option value={id}>{labels[id]}</option>{/each}
     <option value="winrt-compat">{tr('Windows 兼容（实验）')}</option>
     <option value="winrt-compact">{tr('精简广播')}</option>
     <option value="winrt">{tr('Windows 标准')}</option>
    </select>
   </div>
   <p>{model?.Invisible?tr('请先切回所有人可发现，再更改广播方式。'):hints[selection]}</p>
   <div class="line"><small>{tr('蓝牙查找')} · {scans[radio?.scan_status]||radio?.scan_status||tr('未就绪')}</small><button class="primary" disabled={blocked} onclick={()=>configure(selection)}>{selection===model?.Preference?tr('重新启用'):tr('应用')}</button></div>
   {#if !busy&&failedMode&&radio?.discovery_note&&model.NextPreference!==failedMode}
    <button disabled={sending} onclick={saveStartup}>{tr('下次启动使用')} · {labels[failedMode]}</button>
   {/if}
   {#if model.NextPreference}
    <p>{tr('下次启动使用')} · {labels[model.NextPreference]} · {tr('请从托盘退出 HShare 后重新打开。')}</p>
   {/if}
   {#if radio?.gatt_error}<p class="warning">{radio.gatt_error}</p>{/if}
   {#if radio?.gatt_reduced}<p>{tr('已减少接收服务的附加数据，主广播仍在运行。')}</p>{/if}
   {#if radio?.discovery_note}<p>{tr('详见下方广播诊断信息。')}</p>{/if}
   {#if radio?.gatt_status==='StartedWithoutAllAdvertisementData'}<p class="warning">{tr('系统未能广播全部数据，手机可能无法识别电脑。')}</p>{/if}
   {#if mode==='winrt-compat'&&!Object.values(radio?.supplemental??{}).some(status=>status.startsWith('Started('))}
    <p class="warning">{tr('未启动附加广播，当前仅使用基础广播和局域网发现。')}</p>
   {/if}
   <details>
    <summary>{tr('手机找不到电脑？')}</summary>
    <p>{tr('两端开启 WLAN 和蓝牙。解锁手机，打开分享面板并选择所有人可见。可尝试 Windows 兼容或自动选择，列表只显示与当前蓝牙适配器匹配的增强模式。')}</p>
    {#if !conflict}<p>{tr('未发现已知分享服务进程。')}{model?.Check.Trays?.length?tr('检测到管家组件，如仍有问题可从托盘退出管家。'):''}</p>{/if}
    {#if model?.Check.Warning}<p>{model.Check.Warning}</p>{/if}
    <button disabled={openingServices} onclick={openServices}>{openingServices?tr('正在打开…'):tr('打开 Windows 服务')}</button>
    <p>{tr('Windows 可能会请求管理员授权。HShare 不会自动停止服务。')}</p>
   </details>
   <details>
    <summary>{tr('诊断信息')}</summary>
    <div class="diagnosis">
     <div>{tr('蓝牙')} · {radio?.radio_name||radio?.radio_vendor||tr('未识别默认设备')}</div>
     {#if radio?.radio_driver}<div>{tr('驱动')} · {radio.radio_driver} · {radio.radio_hardware}</div>{/if}
     <div>{tr('接收服务')} · {radio?.gatt_status==='Registered'?tr('已注册 · 驱动广播'):radio?.gatt_status||tr('未就绪')}</div>
     <div>{tr('主广播')} · {radio?.slots?radio.slots+' '+tr('路'):radio?.publish_status||tr('未启动')}</div>
     <div>{tr('外设角色')} · {radio?.peripheral_supported?tr('支持'):tr('未检测到')} · {tr('扩展广播')} · {radio?.ext_adv_supported?tr('支持'):tr('未检测到')}</div>
     <div>{tr('当前广播')} · {current}</div>
     {#each detected as id}
      <div>{labels[id]} · {mode===id&&radio?.slots&&!model.Invisible?tr('已启用'):tr('已检测到，启动时验证')}{id==='intel-ioctl'&&radio?.intel_api_ver?' · '+radio.intel_ioctl_vendor+' API '+radio.intel_api_ver:''}</div>
     {:else}
      <div>{tr('未检测到与当前蓝牙适配器匹配的增强接口。')}</div>
     {/each}
     {#if radio?.realtek_dll_available&&!radio?.realtek_available}<div>Realtek DLL · {tr('组件已安装，默认蓝牙未匹配')}</div>{/if}
     {#if radio?.realtek_dll_path}<div>{radio.realtek_dll_path}</div>{/if}
     {#if radio?.intel_pie_available}<div>Intel Wi-Fi PIE · {tr('已检测到可选组件，WLAN 直连时尝试优化 5 GHz 信道。')}</div><div>{radio.intel_pie_path||''}</div>{/if}
     <div>{tr('自定义扫描响应')} · {radio?.slots?tr('已通过增强接口提交'):tr('系统接口未开放')}</div>
     {#if radio?.discovery_note}<div>{tr('选择记录')} · {radio.discovery_note}</div>{/if}
     {#if mode==="winrt-compat"}<div>{tr('附加广播启动结果')}</div>{/if}
     {#each Object.entries(radio?.supplemental??{}) as [name,status]}
      <div>{names[name]??name} · {name.endsWith('_ext')?tr('扩展'):tr('传统')} · {status}</div>
     {/each}
     {#if model?.Stage}<div>{tr('最近进度')} · {model.Stage}</div>{/if}
     <div>{tr('广播启动仅代表系统已接受，请在手机分享面板确认电脑是否可见。')}</div>
     <div>HShare {version}</div>
    </div>
   </details>
   </section>
   {/if}
   {/key}
  {/if}
 </div>
 {/key}
 {#if busy||result}<div class="feedback" role="status">{applying?tr('正在切换广播方式…'):busy?tr('正在处理…'):result}</div>{/if}
 <footer>
  <button disabled={busy||sending} onclick={()=>{listNetworks();configure('')}}>{tr('重新检测')}</button>
  {#if switching}
   <button class="primary" disabled={busy||sending||!model.Ready||(lanSelected&&(!adapters.length||model.Invisible))}
    onclick={()=>switchLAN(lanSelected?adapters:[])}>{lanSelected?tr('切换到同 WLAN'):tr('切换到 WLAN 直连')}</button>
  {:else}
   {#if pendingMode}
    <button class="primary" disabled={blocked} onclick={()=>configure(selection)}>{tr('应用广播方式')}</button>
   {:else}
    <button class="primary" disabled={!!applying} onclick={()=>Window.Close()}>{tr('完成')}</button>
   {/if}
  {/if}
 </footer>
</div>
