declare module '*/wails/runtime.js' {
 export const Call:{ByName<T>(name:string,...args:unknown[]):Promise<T>}
 export const Events:{On(name:string, callback:(event:{data:unknown})=>void):()=>void}
}
declare module '*/wails/runtime.js' { export const Window:{Close():Promise<void>} }
declare module '*.png' { const url:string; export default url }
