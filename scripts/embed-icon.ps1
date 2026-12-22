param([Parameter(Mandatory)][string]$Exe,[Parameter(Mandatory)][string]$Icon)
$ErrorActionPreference='Stop'
if (-not ('HShareIconResource' -as [type])) {
Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.IO;
using System.Runtime.InteropServices;
public static class HShareIconResource {
    [DllImport("kernel32.dll", CharSet=CharSet.Unicode, SetLastError=true)]
    static extern IntPtr BeginUpdateResource(string file, bool delete);
    [DllImport("kernel32.dll", CharSet=CharSet.Unicode, SetLastError=true)]
    static extern bool UpdateResource(IntPtr handle, IntPtr type, IntPtr id, ushort lang, byte[] data, int length);
    [DllImport("kernel32.dll", CharSet=CharSet.Unicode, SetLastError=true)]
    static extern bool EndUpdateResource(IntPtr handle, bool discard);

    static void Write(IntPtr h, int type, int id, byte[] data) {
        if (!UpdateResource(h,(IntPtr)type,(IntPtr)id,0,data,data.Length)) throw new Win32Exception();
    }
    public static void Embed(string exe,string icon) {
        byte[] ico = File.ReadAllBytes(icon);
        int count = BitConverter.ToUInt16(ico,4);
        if (BitConverter.ToUInt32(ico,0)!=65536 || count==0) throw new InvalidDataException(icon);
        IntPtr h = BeginUpdateResource(exe,false);
        if (h==IntPtr.Zero) throw new Win32Exception();
        bool discard = true;
        try {
            // RT_GROUP_ICON replaces each ICO file offset with a 16-bit resource ID.
            byte[] group = new byte[6+14*count];
            Array.Copy(ico,group,6);
            for (int i=0;i<count;i++) {
                int p=6+i*16;
                int offset=BitConverter.ToInt32(ico,p+12);
                byte[] image=new byte[BitConverter.ToInt32(ico,p+8)];
                Array.Copy(ico,offset,image,0,image.Length);
                Write(h,3,i+1,image);
                Array.Copy(ico,p,group,6+i*14,12);
                Array.Copy(BitConverter.GetBytes((ushort)(i+1)),0,group,18+i*14,2);
            }
            Write(h,14,3,group); // Wails uses group 3.
            discard=false;
        } finally {
            if (!EndUpdateResource(h,discard)) throw new Win32Exception();
        }
    }
}
'@
}
[HShareIconResource]::Embed((Resolve-Path -LiteralPath $Exe).Path,(Resolve-Path -LiteralPath $Icon).Path)
