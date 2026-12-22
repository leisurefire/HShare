# Export the shared artwork for WebView2, the tray and the Windows shell.
$ErrorActionPreference='Stop'
Add-Type -AssemblyName System.Drawing
$desktop=Join-Path (Split-Path -Parent $PSScriptRoot) 'desktop'
function Export-HShareArtwork([Drawing.Image]$source,[string]$name) {
$sizes=@(16,20,24,32,40,48,64,96,128,256)
$images=[Collections.Generic.List[byte[]]]::new()
 foreach($size in $sizes) {
  $bmp=[Drawing.Bitmap]::new($size,$size)
  $g=[Drawing.Graphics]::FromImage($bmp)
  $stream=[IO.MemoryStream]::new()
  try {
   $g.InterpolationMode='HighQualityBicubic'
   $g.PixelOffsetMode='HighQuality'
   $g.DrawImage($source,[Drawing.Rectangle]::new(0,0,$size,$size))
   $bmp.Save($stream,[Drawing.Imaging.ImageFormat]::Png)
   $images.Add($stream.ToArray())
  } finally {$stream.Dispose();$g.Dispose();$bmp.Dispose()}
 }
[IO.File]::WriteAllBytes("$desktop\$name.png",$images[$images.Count-1])
$writer=[IO.BinaryWriter]::new([IO.File]::Create("$desktop\$name.ico"))
try {
 $writer.Write([uint16]0)
 $writer.Write([uint16]1)
 $writer.Write([uint16]$images.Count)
 $offset=6+16*$images.Count
 for($i=0;$i -lt $images.Count;$i++){
  $dim=$sizes[$i] % 256
  $writer.Write([byte[]]@($dim,$dim,0,0,1,0,32,0))
  $writer.Write([int]$images[$i].Length)
  $writer.Write([int]$offset)
  $offset+=$images[$i].Length
 }
 foreach($image in $images){$writer.Write($image)}
} finally {$writer.Dispose()}
}
foreach($name in @('icon','folder')){
 $source=[Drawing.Bitmap]::FromFile("$desktop\$name-source.png")
 try {Export-HShareArtwork $source $name} finally {$source.Dispose()}
}
