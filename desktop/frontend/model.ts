import {tr} from './i18n'
import {Call} from '/wails/runtime.js'
 type Peer={Key:string,Waiting:boolean,Uncertain:boolean,Local:string,bleSummary?:string,summary:string,nickname:string,deviceType:number,bleAddr?:string,ip?:string}
 type Task={id:string,direction:string,kind:string,peerName:string,files:string[],done:number,bytes:number,state:string,error?:string,started:string,sha256?:string,contentMatch?:boolean}
 type Radio={stop_unconfirmed:boolean,scan_status:string,scan_error:string,radio_name:string,radio_vendor:string,radio_driver:string,radio_hardware:string,discovery_note:string,realtek_available:boolean,realtek_ioctl_available:boolean,qualcomm_hci_available:boolean,mediatek_ioctl_available:boolean,intel_pie_available:boolean,intel_pie_path:string,adv_mode:string,supplemental:Record<string,string>,backend_used:string,slots:number,gatt_status:string,gatt_error:string,publish_status:string,intel_ioctl_available:boolean,intel_ioctl_vendor:string,intel_api_ver:number,realtek_dll_path:string,realtek_dll_available:boolean,peripheral_supported:boolean,ext_adv_supported:boolean}
 export type Model={Working:boolean,Packing:boolean,AlwaysAllow:boolean,RespectFullscreen:boolean,Invisible:boolean,Alias:string,ShareNickname:string,LANName:string,LAN:string,LANFailed:boolean,LANWaiting:boolean,LANAdapters:string[],LANAddresses:string[],Preference:string,Mica:boolean,Stage:string,Issue:string,Radio:Radio,Check:{Windows:boolean,Conflicts:string[],Trays:string[],Warning:string},Ready:boolean,Name:string,Folder:string,Failure:string,Bluetooth:boolean,Message:string,Peers:Peer[],Tasks:Task[],Requests:{ID:string,Peer:string,Kind:string,Files:string[],Size:number}[],Files:{Name:string,Size:number,ID:number,Directory:boolean}[]}
 export const call=<T,>(name:string,...args:unknown[])=>Call.ByName<T>('main.Desktop.'+name,...args)
 const profiles:Record<string,string>={compat:'winrt-compat',compact:'winrt-compact','gatt-0e-pure':'gatt'}
 export const labels:Record<string,string>={'intel-ioctl':tr('Intel 增强'),'realtek-ioctl':tr('Realtek 驱动增强'),'qualcomm-hci':tr('Qualcomm 增强'),'mediatek-ioctl':tr('MediaTek 增强'),'realtek-dll':tr('Realtek 组件增强'),'winrt':tr('Windows 标准'),'winrt-compat':tr('Windows 兼容'),'winrt-compact':tr('精简广播'),gatt:tr('仅 GATT')}
 export function currentStatus(model?:Model){
  const radio=model?.Radio,mode=radioMode(radio)
  return radio?.stop_unconfirmed?tr('广播停止未确认'):model?.Invisible?tr('不可发现'):model?.LAN?(model.LANFailed?tr('局域网已断开'):model.LANWaiting?tr('等待网络恢复'):tr('同 WLAN')):labels[mode]||tr('蓝牙未就绪')
 }

 export function radioMode(radio?:Radio){
  return radio?.backend_used==='winrt'?(profiles[radio.adv_mode]||'winrt'):radio?.backend_used||''
 }
 export function errorMessage(e:unknown){return e instanceof Error?e.message:String(e)}
