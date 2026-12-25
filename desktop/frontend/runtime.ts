// The embedded Tauri runtime is supplied by the host, including in offline builds.
declare global {
 interface Window {
  __TAURI__: {
   core:{invoke<T>(command:string,args:Record<string,unknown>):Promise<T>}
   event:{listen(name:string,callback:(event:{payload:unknown})=>void):Promise<()=>void>}
   window:{getCurrentWindow():{close():Promise<void>}}
  }
 }
}
export const call=<T,>(name:string,...args:unknown[])=>window.__TAURI__.core.invoke<T>('desktop',{name,args})
export const Events={
 On(name:string,callback:(event:{data:unknown})=>void){
  const listener=window.__TAURI__.event.listen(name,e=>callback({data:e.payload}))
  return ()=>{void listener.then(stop=>stop())}
 }
}
export const Window={Close:()=>window.__TAURI__.window.getCurrentWindow().close()}
