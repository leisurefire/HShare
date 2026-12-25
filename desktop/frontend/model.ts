import {locale,tr} from './i18n'
export {call} from './runtime'
 type Peer={Key:string,Waiting:boolean,Uncertain:boolean,Local:string,bleSummary?:string,summary:string,nickname:string,deviceType:number,bleAddr?:string,ip?:string}
 type Task={id:string,direction:string,kind:string,peerName:string,files:string[],done:number,bytes:number,state:string,error?:string,started:string}
 type Radio={advertising_ready?:boolean,stop_unconfirmed:boolean,scan_status:string,scan_error:string,radio_name:string,radio_vendor:string,radio_driver:string,radio_hardware:string,discovery_note:string,realtek_available:boolean,realtek_ioctl_available:boolean,qualcomm_hci_available:boolean,mediatek_ioctl_available:boolean,intel_pie_available:boolean,intel_pie_path:string,adv_mode:string,backend_used:string,slots:number,gatt_status:string,gatt_error:string,publish_status:string,intel_ioctl_available:boolean,intel_ioctl_vendor:string,intel_api_ver:number,realtek_dll_path:string,realtek_dll_available:boolean,peripheral_supported:boolean,ext_adv_supported:boolean}
 export type Model={Working:boolean,Packing:boolean,AlwaysAllow:boolean,RespectFullscreen:boolean,Invisible:boolean,Alias:string,ShareNickname:string,LANName:string,LAN:string,LANFailed:boolean,LANWaiting:boolean,LANAdapters:string[],LANAddresses:string[],Preference:string,Mica:boolean,Stage:string,Issue:string,Radio:Radio,Check:{Windows:boolean,Conflicts:string[],Trays:string[],Warning:string},Ready:boolean,Name:string,Folder:string,Failure:string,Bluetooth:boolean,Message:string,Peers:Peer[],Tasks:Task[],Requests:{ID:string,Peer:string,Kind:string,Files:string[],Size:number,Summary?:string,Thumbnail?:string}[],Files:{Name:string,Size:number,ID:number,Directory:boolean}[]}

 export const labels:Record<string,string>={'intel-ioctl':tr('Intel 增强'),'realtek-ioctl':tr('Realtek 驱动增强'),'qualcomm-hci':tr('Qualcomm 增强'),'mediatek-ioctl':tr('MediaTek 增强'),'realtek-dll':tr('Realtek 组件增强')}
 export function currentStatus(model?:Model){
  const radio=model?.Radio,mode=radioMode(radio)
  return radio?.stop_unconfirmed?tr('广播停止未确认'):model?.Invisible?tr('不可发现'):model?.LAN?(model.LANFailed?tr('局域网已断开'):model.LANWaiting?tr('等待网络恢复'):tr('同 WLAN')):radio?.advertising_ready===false?tr('广播未启动'):labels[mode]||tr('蓝牙未就绪')
 }

 export function radioMode(radio?:Radio){
  if(radio?.advertising_ready===false)return ''
  return radio?.backend_used||''
 }
 export function errorMessage(e:unknown){
  const message=e instanceof Error?e.message:String(e)
  if(message.includes('previewOK=false'))return tr('对端在预览确认前返回拒绝，无法判断是否显示了接收提示。')
  if(message.includes('previewOK=true')&&message.includes('rejected'))return tr('对端已回执预览，随后返回拒绝。接收提示可能未显示。')
  if(message==='declined')return tr('接收端未同意此次传输。')
  if(locale==='en')return message
  if(/mobile hotspot already in use/i.test(message))return '移动热点正在使用中。请改用同 WLAN 分享，或关闭热点后重试 WLAN 直连。'
  if(/wi[‑ -]?fi direct (startup |connection )?timed out/i.test(message))return 'WLAN 直连超时，请检查两端的 WLAN 和蓝牙。'
  if(/wi[‑ -]?fi direct (stopped|aborted)/i.test(message))return 'WLAN 直连已停止。'
  if(/wi[‑ -]?fi direct requires IPv4/i.test(message))return 'WLAN 直连需要 IPv4。'
  if(/wi[‑ -]?fi direct|\bp2p\b/i.test(message))return 'WLAN 直连失败，请打开两端的 WLAN，关闭热点后重试。'
  return message
 }
