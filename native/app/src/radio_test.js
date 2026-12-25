(async()=>{
 const select=()=>document.querySelector('#broadcast')
 if(window.testing||!select()||select().disabled)return
 window.testing=true
 const call=(name,...args)=>window.__TAURI__.core.invoke('desktop',{name,args})
 const pause=ms=>new Promise(r=>setTimeout(r,ms))
 const log=[]
 try{
   const initial=(await call('Snapshot')).Preference
   const steps=initial==='auto'?['','intel-ioctl','auto']:['','auto','intel-ioctl']
   for(const target of steps){
     if(target){
       select().value=target
       select().dispatchEvent(new Event('change',{bubbles:true}))
       await pause(350)
       if(select().value!==target)throw Error('select reset '+target)
       const button=document.querySelector(target==='auto'?'footer button.primary':'.line button.primary')
       if(!button||button.disabled)throw Error('cannot apply')
       button.click()
       await pause(350)
       while(select().disabled)await pause(150)
     }
     await pause(1000)
     const {Radio:r,Preference:p}=await call('Snapshot')
     const actual=r.backend_used
     log.push([target,actual,p,select().value,r.advertising_ready,r.gatt_status,r.publish_status,r.discovery_note,document.querySelector('.feedback')?.innerText,document.querySelector('.active-method')?.innerText])
     if([...select().options].some(o=>o.value.startsWith('winrt'))||actual!=='intel-ioctl'||p!==(target||initial)||select().value!==p||!r.advertising_ready||r.slots!==3)throw Error('mode mismatch')
     if(!target)await pause(6000)
   }
   await call('SmokeResult',true,log)
 }catch(e){await call('SmokeResult',false,String(e),log)}
})()
