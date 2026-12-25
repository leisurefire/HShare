<script lang="ts">
 import {tr,locale} from './i18n'
 import {Window} from './runtime'
 import {onMount} from 'svelte'
 import Icon from './Icon.svelte'
 import {call,type Model} from './model'
 let {model}:{model:Model}=$props()
 let busy=$state(false), result=$state('')
 let shareNickname=$state(''),alias=$state(''),device=$state(''),folder=$state('')
 let distinctNickname=$derived(shareNickname.trim()!==''&&shareNickname.trim().toLowerCase()!==device.trim().toLowerCase())
 let phoneName=$derived(device.trim()?(distinctNickname?shareNickname.trim()+tr('的'):'')+device.trim():tr('请输入设备名称'))
 let longName=$derived(new TextEncoder().encode((distinctNickname?shareNickname.trim():'')+device.trim()).length>(distinctNickname?24:25))
 function editProfile(){
  alias=model?.Alias||'';shareNickname=model?.ShareNickname||'';device=model?.Name||'';folder=model?.Folder||''
 }
 onMount(editProfile)
 async function browse(){
  busy=true;result=''
  try{folder=(await call<string>('PickFolder'))||folder}
  catch(e){result=e instanceof Error?e.message:String(e)}finally{busy=false}
 }
 async function saveProfile(){
  busy=true;result=''
  try{await call('SaveProfile',alias,shareNickname,device,folder);await Window.Close()}
  catch(e){result=e instanceof Error?e.message:String(e)}
  finally{busy=false}
 }

</script>
<svelte:window onkeydown={e=>{if(e.key==='Escape'&&!busy)Window.Close()}}/>
<div class="panel" class:mica={model.Mica}>
 <h1 data-tauri-drag-region><Icon k="pc" w={20}/>{tr('本机资料')}</h1>
  <div class="panelbody profile">
   <div class="name-preview">
    <span class="computer"><Icon k={'pc'} w={32}/></span>
    <span><small>{tr('手机分享面板预览')}</small><strong>{model.LAN?device.trim()||tr('请输入设备名称'):phoneName}</strong></span>
   </div>
   <div class="name-fields">
    <div><label for="shareNickname">{tr('分享昵称')}</label>
     <input id="shareNickname" placeholder={tr('选填，例如小林')} autocomplete="off" maxlength="40" bind:value={shareNickname}/></div>
    <span>{locale==='zh-CN'?tr('的'):''}</span>
    <div><label for="device">{tr('设备名称')}</label>
     <input id="device" autocomplete="off" placeholder={tr('例如 MagicBook')} maxlength="40" bind:value={device}/></div>
   </div>
   <p>{tr('分享昵称对附近设备可见。留空或与设备名相同时，只广播设备名。显示方式由手机决定。')}</p>
   {#if longName&&!model.LAN}<p class="warning">{tr('名称较长，传统蓝牙广播会缩短显示。')}</p>{/if}
   {#if model?.LAN}<p>{tr('同 WLAN 分享只显示设备名称。')}</p>{/if}
   <label for="folder">{tr('接收文件夹')}</label>
   <div class="line"><input id="folder" bind:value={folder} title={folder}/><button disabled={busy} onclick={browse}>{tr('浏览…')}</button></div>
   <p>{tr('只影响新收到的文件，原有文件保留在原目录。')}</p>
   <label for="alias">{tr('本机昵称')} <small>{tr('仅自己可见')}</small></label>
   <input id="alias" placeholder={tr('选填，仅用于侧栏')} autocomplete="off" maxlength="40" bind:value={alias}/>
   {#if result}<p class="warning" role="alert">{result}</p>{/if}
  </div>
  <footer><button disabled={busy} onclick={()=>Window.Close()}>{tr('取消')}</button><button class="primary" disabled={busy||model.Working||!device.trim()||!folder.trim()} onclick={saveProfile}>{tr('保存')}</button></footer>
</div>
