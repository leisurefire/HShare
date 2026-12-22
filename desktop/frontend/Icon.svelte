<script lang="ts">
 const lines={
  info:'M12 11v6m0-10v.3M22 12a10 10 0 1 1-20 0 10 10 0 1 1 20 0',
  gear:'M10 2h4l.6 2.6 2.5 1.5 2.6-.7 2 3.5-1.9 1.9v2.6l1.9 1.9-2 3.5-2.6-.7-2.5 1.5L14 22h-4l-.6-2.4-2.5-1.5-2.6.7-2-3.5 1.9-1.9v-2.6L2.3 9l2-3.6 2.6.7 2.5-1.5zM15.5 12a3.5 3.5 0 1 1-7 0 3.5 3.5 0 1 1 7 0',
  refresh:'M20 4v6h-6M20 10a8.5 8.5 0 1 0 0 5',
  arrow:'M9 5l7 7-7 7',
  folder:'M3 7V5a2 2 0 012-2h5l3 3h7a2 2 0 012 2v2M2 9h20l-2 11H4Z',
  pc:'M4 4h16v12H4zM2 20h20', phone:'M6 4q0-2 2-2h8q2 0 2 2v16q0 2-2 2H8q-2 0-2-2zM11 18h2',
  file:'M5 3h9l5 5v13H5zM14 3v6h5M9 13h6M9 17h4',text:'M4 7V4h16v3M12 4v16M8 20h8',
  send:'M3 10 21 3l-7 18-3-8zM11 13 21 3',x:'M6 6l12 12M6 18 18 6',add:'M5 12h14M12 5v14',
  tick:'M4 12l5 5L20 6',history:'M3 4v5h5M4 8a9 9 0 1 1-1 7M12 7v6l4 2',
  down:'M12 3v17m-7-7 7 7 7-7',up:'M12 21V4m-7 7 7-7 7 7',bt:'M5 6l13 12-6 4V2l6 4L5 18',
  wifi:'M2 8q10-9 20 0M5 12q7-6 14 0M8 16q4-3 8 0M12 20h.1',
  shield:'M12 2 3 5v6q0 7 9 11 9-4 9-11V5zM8 12l3 3 5-6',
  scan:'M5 5a10 10 0 0 0 0 14M19 5a10 10 0 0 1 0 14M8 8a6 6 0 0 0 0 8M16 8a6 6 0 0 1 0 8M12 11v2'
 }

 let {k,w=18}:{k:keyof typeof lines,w?:number}=$props()
</script>
<svg width={w} height={w} viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d={lines[k]}/></svg>
