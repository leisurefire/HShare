<script lang="ts">
 import {onMount} from 'svelte'
 import Icon from './Icon.svelte'
 import {call} from './runtime'
 let {id}:{id:number}=$props()
 let src=$state('')
 onMount(()=>{
  let active=true
  call<string|null>('Thumbnail',id).then(uri=>{
   if(active && uri && /^data:image\/(png|jpeg);base64,/.test(uri)) src=uri
  }).catch(()=>{})
  return ()=>{active=false}
 })
</script>
{#if src}
 <img class="file-preview" {src} alt="" onerror={()=>src=''}/>
{:else}
 <Icon k="file" w={20}/>
{/if}
