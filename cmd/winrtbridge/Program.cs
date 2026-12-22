using System;
using System.Collections.Concurrent;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Net;
using System.Net.NetworkInformation;
using System.Net.Sockets;
using System.Runtime.InteropServices;
using System.Text;
using System.Threading;
using System.Web.Script.Serialization;
using Microsoft.Win32;
using Windows.Devices.Enumeration;
using Windows.Devices.Bluetooth;
using Windows.Devices.Bluetooth.Advertisement;
using Windows.Devices.Bluetooth.GenericAttributeProfile;
using Windows.Devices.WiFiDirect;
using Windows.Foundation;
using Windows.Security.Credentials;
using Windows.Storage.Streams;

namespace HonShareWinRT
{
    internal static class WlanNative
    {
        private const uint WlanIntfOpcodeChannelNumber = 8;

        [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
        private struct WLAN_INTERFACE_INFO
        {
            public Guid InterfaceGuid;
            [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 256)]
            public string strInterfaceDescription;
            public uint isState; // 1 = wlan_interface_state_connected
        }

        [DllImport("wlanapi.dll")]
        private static extern uint WlanOpenHandle(uint dwClientVersion, IntPtr pReserved, out uint pdwNegotiatedVersion, out IntPtr phClientHandle);

        [DllImport("wlanapi.dll")]
        private static extern uint WlanCloseHandle(IntPtr hClientHandle, IntPtr pReserved);

        [DllImport("wlanapi.dll")]
        private static extern uint WlanEnumInterfaces(IntPtr hClientHandle, IntPtr pReserved, out IntPtr ppInterfaceList);

        [DllImport("wlanapi.dll")]
        private static extern uint WlanQueryInterface(IntPtr hClientHandle, ref Guid pInterfaceGuid, uint OpCode, IntPtr pReserved, out uint pdwDataSize, out IntPtr ppData, IntPtr pWlanOpcodeValueType);

        [DllImport("wlanapi.dll")]
        private static extern void WlanFreeMemory(IntPtr pMemory);

        public static int ChannelToFreqMHz(int ch)
        {
            if (ch >= 1 && ch <= 13) return 2407 + ch * 5;
            if (ch == 14) return 2484;
            if (ch >= 32 && ch <= 177) return 5000 + ch * 5;
            return 0;
        }

        public static void GetCurrentChannelAndFreq(out int channel, out int freqMHz)
        {
            channel = 0;
            freqMHz = 0;
            IntPtr handle = IntPtr.Zero;
            IntPtr listPtr = IntPtr.Zero;
            try
            {
                uint ver;
                if (WlanOpenHandle(2, IntPtr.Zero, out ver, out handle) != 0) return;
                if (WlanEnumInterfaces(handle, IntPtr.Zero, out listPtr) != 0 || listPtr == IntPtr.Zero) return;

                int count = Marshal.ReadInt32(listPtr, 0);
                int infoSize = Marshal.SizeOf(typeof(WLAN_INTERFACE_INFO));
                IntPtr cur = IntPtr.Add(listPtr, 8);
                for (int i = 0; i < count; i++)
                {
                    var info = (WLAN_INTERFACE_INFO)Marshal.PtrToStructure(cur, typeof(WLAN_INTERFACE_INFO));
                    cur = IntPtr.Add(cur, infoSize);
                    // Prefer connected interface (state == 1), otherwise still try querying
                    uint dataSize;
                    IntPtr dataPtr = IntPtr.Zero;
                    Guid g = info.InterfaceGuid;
                    if (WlanQueryInterface(handle, ref g, WlanIntfOpcodeChannelNumber, IntPtr.Zero, out dataSize, out dataPtr, IntPtr.Zero) == 0 && dataPtr != IntPtr.Zero && dataSize >= 4)
                    {
                        int ch = Marshal.ReadInt32(dataPtr);
                        WlanFreeMemory(dataPtr);
                        int freq = ChannelToFreqMHz(ch);
                        if (freq > 0)
                        {
                            channel = ch;
                            freqMHz = freq;
                            if (info.isState == 1) return;
                        }
                    }
                }
            }
            catch
            {
                // Ignore WLAN query errors; caller falls back to default.
            }
            finally
            {
                if (listPtr != IntPtr.Zero) WlanFreeMemory(listPtr);
                if (handle != IntPtr.Zero) WlanCloseHandle(handle, IntPtr.Zero);
            }
        }
    }

    internal sealed class RawAdvSlot
    {
        public byte[] AdvData;
        public byte[] ScanRspData;
        public byte[] RandomMac; // optional 6 bytes; null => Public BT MAC (matches WinRT GattServiceProvider)
    }

    // Pure Win32 SetupAPI + DeviceIoControl client for Intel OEM Bluetooth Multi-Adv
    // driver interfaces (HONOR and Huawei Intel BT drivers). Requires no vendor DLLs
    // and no elevation on supported Intel BT adapters.
    internal sealed class IntelIoctlAdv
    {
        private static readonly Guid GuidHonorIntel = new Guid("EA008209-0771-41D9-B3F6-844A2B10AA95");
        private static readonly Guid GuidHuaweiIntel = new Guid("E8FDE9E7-195A-459F-9C51-DC148F3D4115");

        // Hardware multi-advertising slot Feature IDs supported by Intel OEM BT drivers.
        private static readonly ushort[] FeatureSlots = new ushort[] { 0xFBE8, 0xFBE9, 0xFBEB, 0xFBED, 0xFBEF };

        private const uint IoctlStartMultiAdv = 0xFFDC3A08u;
        private const uint IoctlStopMultiAdv = 0xFFDC3A0Cu;
        private const uint IoctlRemoveAdvConfig = 0xFFDC3A14u;
        private const uint IoctlAdvGetApiVer = 0xFFDC3A1Cu;
        private const uint IoctlSetAdvConfigExtend = 0xFFDC3A20u;

        private const uint DIGCF_PRESENT = 0x02;
        private const uint DIGCF_DEVICEINTERFACE = 0x10;
        private const uint GENERIC_READ = 0x80000000u;
        private const uint GENERIC_WRITE = 0x40000000u;
        private const uint FILE_SHARE_READ = 1u;
        private const uint FILE_SHARE_WRITE = 2u;
        private const uint OPEN_EXISTING = 3u;
        private static readonly IntPtr INVALID_HANDLE_VALUE = new IntPtr(-1);

        [StructLayout(LayoutKind.Sequential)]
        private struct SP_DEVICE_INTERFACE_DATA
        {
            public uint cbSize;
            public Guid InterfaceClassGuid;
            public uint Flags;
            public IntPtr Reserved;
        }

        [DllImport("setupapi.dll", SetLastError = true, CharSet = CharSet.Unicode)]
        private static extern IntPtr SetupDiGetClassDevsW(ref Guid classGuid, string enumerator, IntPtr hwndParent, uint flags);

        [DllImport("setupapi.dll", SetLastError = true)]
        private static extern bool SetupDiEnumDeviceInterfaces(IntPtr devInfoSet, IntPtr devInfoData, ref Guid interfaceClassGuid, uint memberIndex, ref SP_DEVICE_INTERFACE_DATA devInterfaceData);

        [DllImport("setupapi.dll", SetLastError = true, CharSet = CharSet.Unicode)]
        private static extern bool SetupDiGetDeviceInterfaceDetailW(IntPtr devInfoSet, ref SP_DEVICE_INTERFACE_DATA devInterfaceData, IntPtr detailData, uint detailDataSize, out uint requiredSize, IntPtr devInfoData);

        [DllImport("setupapi.dll", SetLastError = true)]
        private static extern bool SetupDiDestroyDeviceInfoList(IntPtr devInfoSet);

        [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
        private static extern IntPtr CreateFileW(string lpFileName, uint dwDesiredAccess, uint dwShareMode, IntPtr lpSecurityAttributes, uint dwCreationDisposition, uint dwFlagsAndAttributes, IntPtr hTemplateFile);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool DeviceIoControl(IntPtr hDevice, uint dwIoControlCode, byte[] lpInBuffer, uint nInBufferSize, byte[] lpOutBuffer, uint nOutBufferSize, out uint lpBytesReturned, IntPtr lpOverlapped);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool CloseHandle(IntPtr hObject);

        private IntPtr _handle = INVALID_HANDLE_VALUE;
        private string _vendor = "";
        private uint _apiVer = 0;
        private readonly List<ushort> _activeFids = new List<ushort>();
        private List<RawAdvSlot> _lastSlots = null;
        private ushort _lastIntervalUnits = 0x50;

        public string Vendor { get { return _vendor; } }
        public uint ApiVersion { get { return _apiVer; } }
        public bool IsActive { get { return _handle != INVALID_HANDLE_VALUE && _activeFids.Count > 0; } }

        public static bool Probe(out string vendor, out uint apiVer, out string devicePath)
        {
            vendor = "";
            apiVer = 0;
            devicePath = "";
            string path;
            IntPtr h = OpenAny(out vendor, out path);
            if (h == INVALID_HANDLE_VALUE) return false;
            try
            {
                devicePath = path;
                byte[] outBuf = new byte[4];
                uint ret;
                if (DeviceIoControl(h, IoctlAdvGetApiVer, null, 0, outBuf, 4, out ret, IntPtr.Zero) && ret >= 4)
                {
                    apiVer = BitConverter.ToUInt32(outBuf, 0);
                    return true;
                }
                return false;
            }
            finally
            {
                CloseHandle(h);
            }
        }

        private static string FindDevicePath(Guid guid)
        {
            IntPtr hInfo = SetupDiGetClassDevsW(ref guid, null, IntPtr.Zero, DIGCF_PRESENT | DIGCF_DEVICEINTERFACE);
            if (hInfo == INVALID_HANDLE_VALUE || hInfo == IntPtr.Zero) return null;
            try
            {
                var ifData = new SP_DEVICE_INTERFACE_DATA();
                ifData.cbSize = (uint)Marshal.SizeOf(typeof(SP_DEVICE_INTERFACE_DATA));
                if (!SetupDiEnumDeviceInterfaces(hInfo, IntPtr.Zero, ref guid, 0, ref ifData)) return null;

                uint reqSize = 0;
                SetupDiGetDeviceInterfaceDetailW(hInfo, ref ifData, IntPtr.Zero, 0, out reqSize, IntPtr.Zero);
                if (reqSize < 8) return null;

                IntPtr buf = Marshal.AllocHGlobal((int)reqSize);
                try
                {
                    // On x64 Unicode, SP_DEVICE_INTERFACE_DETAIL_DATA_W.cbSize is 8 (4B uint + 2B WCHAR + 2B pad).
                    Marshal.WriteInt32(buf, IntPtr.Size == 8 ? 8 : 6);
                    uint dummy;
                    if (!SetupDiGetDeviceInterfaceDetailW(hInfo, ref ifData, buf, reqSize, out dummy, IntPtr.Zero)) return null;
                    return Marshal.PtrToStringUni(IntPtr.Add(buf, 4));
                }
                finally
                {
                    Marshal.FreeHGlobal(buf);
                }
            }
            finally
            {
                SetupDiDestroyDeviceInfoList(hInfo);
            }
        }

        private static IntPtr OpenAny(out string vendor, out string path)
        {
            var candidates = new[]
            {
                Tuple.Create("honor", GuidHonorIntel),
                Tuple.Create("huawei", GuidHuaweiIntel)
            };
            foreach (var c in candidates)
            {
                string p = FindDevicePath(c.Item2);
                if (string.IsNullOrEmpty(p)) continue;
                IntPtr h = CreateFileW(p, GENERIC_READ | GENERIC_WRITE, FILE_SHARE_READ | FILE_SHARE_WRITE, IntPtr.Zero, OPEN_EXISTING, 0, IntPtr.Zero);
                if (h != INVALID_HANDLE_VALUE && h != IntPtr.Zero)
                {
                    vendor = c.Item1;
                    path = p;
                    return h;
                }
            }
            vendor = "";
            path = "";
            return INVALID_HANDLE_VALUE;
        }

        public static byte[] BuildSetAdvConfigExtend(ushort featureId, byte[] advData, byte[] scanRsp, ushort intervalUnits, byte[] randomMac)
        {
            if (advData == null) advData = new byte[0];
            if (advData.Length > 251) throw new ArgumentException("advData exceeds 251 bytes");
            if (scanRsp != null && scanRsp.Length > 251) throw new ArgumentException("scanRsp exceeds 251 bytes");
            if (intervalUnits < 0x0020) intervalUnits = 0x0050;

            bool hasScanRsp = scanRsp != null && scanRsp.Length > 0;
            bool hasRandomMac = randomMac != null && randomMac.Length == 6;

            byte[] buf = new byte[0x224]; // 548 bytes exact ABI

            // Header [0x000..0x005]
            buf[0x000] = (byte)(featureId & 0xFF);
            buf[0x001] = (byte)(featureId >> 8);
            buf[0x002] = 0xFF;
            buf[0x003] = 0xFF; // infinite duration
            buf[0x004] = 0x01;
            buf[0x005] = 0x00; // count = 1

            // MultiAdvParam [0x006..0x01D] (24 bytes)
            buf[0x006] = 0x13; // Legacy Connectable + Scannable Undirected (ADV_IND)
            buf[0x007] = 0x00;
            buf[0x008] = (byte)(intervalUnits & 0xFF);
            buf[0x009] = (byte)(intervalUnits >> 8);
            buf[0x00A] = 0x00;
            buf[0x00B] = (byte)(intervalUnits & 0xFF);
            buf[0x00C] = (byte)(intervalUnits >> 8);
            buf[0x00D] = 0x00;
            buf[0x00E] = 0x07; // Advertising channels 37, 38, 39
            buf[0x00F] = hasRandomMac ? (byte)0x01 : (byte)0x00; // 0 = Public BT MAC, 1 = Static Random
            buf[0x019] = 0x01; // Primary PHY = LE 1M
            buf[0x01B] = 0x01; // Secondary PHY = LE 1M

            // AdvData [0x01E..0x11B] (254 bytes)
            buf[0x01E] = 0x03; // Complete data
            buf[0x01F] = 0x00; // Fragment preference
            buf[0x020] = (byte)advData.Length;
            if (advData.Length > 0)
            {
                System.Buffer.BlockCopy(advData, 0, buf, 0x021, advData.Length);
            }

            // Presence bitmask [0x11C..0x11F]: bit0 = ScanRsp present, bit1 = RandomAddress present
            uint flags = (hasScanRsp ? 1u : 0u) | (hasRandomMac ? 2u : 0u);
            buf[0x11C] = (byte)(flags & 0xFF);
            buf[0x11D] = (byte)((flags >> 8) & 0xFF);
            buf[0x11E] = (byte)((flags >> 16) & 0xFF);
            buf[0x11F] = (byte)((flags >> 24) & 0xFF);

            // ScanRspData [0x120..0x21D] (254 bytes)
            if (hasScanRsp)
            {
                buf[0x120] = 0x03; // Complete data
                buf[0x121] = 0x00;
                buf[0x122] = (byte)scanRsp.Length;
                System.Buffer.BlockCopy(scanRsp, 0, buf, 0x123, scanRsp.Length);
            }

            // RandomAddress [0x21E..0x223] (6 bytes)
            if (hasRandomMac)
            {
                System.Buffer.BlockCopy(randomMac, 0, buf, 0x21E, 6);
            }

            return buf;
        }

        public Dictionary<string, object> StartSlots(List<RawAdvSlot> slots, ushort intervalUnits)
        {
            StopAll();
            if (slots == null || slots.Count == 0)
            {
                throw new ArgumentException("intel-ioctl requires at least one advertising slot");
            }

            string path;
            _handle = OpenAny(out _vendor, out path);
            if (_handle == INVALID_HANDLE_VALUE)
            {
                throw new Exception("No Intel OEM Bluetooth Multi-Adv interface found (HONOR/Huawei GUIDs unavailable)");
            }

            uint ret;
            byte[] verBuf = new byte[4];
            if (DeviceIoControl(_handle, IoctlAdvGetApiVer, null, 0, verBuf, 4, out ret, IntPtr.Zero) && ret >= 4)
            {
                _apiVer = BitConverter.ToUInt32(verBuf, 0);
            }

            var started = new List<string>();
            int count = Math.Min(slots.Count, FeatureSlots.Length);
            for (int i = 0; i < count; i++)
            {
                ushort fid = FeatureSlots[i];
                var slot = slots[i];
                byte[] cfg = BuildSetAdvConfigExtend(fid, slot.AdvData, slot.ScanRspData, intervalUnits, slot.RandomMac);

                // Clean any stale config on this feature ID first.
                byte[] fid2 = new byte[] { (byte)(fid & 0xFF), (byte)(fid >> 8) };
                DeviceIoControl(_handle, IoctlStopMultiAdv, fid2, 2, null, 0, out ret, IntPtr.Zero);
                DeviceIoControl(_handle, IoctlRemoveAdvConfig, fid2, 2, null, 0, out ret, IntPtr.Zero);

                int lastErr = 0;
                bool ok = false;
                for (int attempt = 0; attempt < 3; attempt++)
                {
                    if (!DeviceIoControl(_handle, IoctlSetAdvConfigExtend, cfg, (uint)cfg.Length, null, 0, out ret, IntPtr.Zero))
                    {
                        lastErr = Marshal.GetLastWin32Error();
                        Thread.Sleep(120);
                        continue;
                    }
                    byte[] startIn = new byte[] { (byte)(fid & 0xFF), (byte)(fid >> 8), 0x00, 0x00 };
                    if (!DeviceIoControl(_handle, IoctlStartMultiAdv, startIn, 4, null, 0, out ret, IntPtr.Zero))
                    {
                        lastErr = Marshal.GetLastWin32Error();
                        DeviceIoControl(_handle, IoctlRemoveAdvConfig, fid2, 2, null, 0, out ret, IntPtr.Zero);
                        Thread.Sleep(120);
                        continue;
                    }
                    ok = true;
                    break;
                }
                if (!ok)
                {
                    StopAll();
                    throw new Exception(string.Format("Intel IOCTL slot {0} (0x{1:X4}) failed: win32={2}", i, fid, lastErr));
                }
                _activeFids.Add(fid);
                started.Add(string.Format("0x{0:X4}(adv={1}B,sr={2}B)", fid,
                    slot.AdvData != null ? slot.AdvData.Length : 0,
                    slot.ScanRspData != null ? slot.ScanRspData.Length : 0));
            }
            _lastSlots = new List<RawAdvSlot>(slots);
            _lastIntervalUnits = intervalUnits;

            return new Dictionary<string, object>
            {
                { "intel_vendor", _vendor },
                { "intel_api_ver", (int)_apiVer },
                { "intel_slots", started }
            };
        }

        // Re-arms connectable legacy ADV_IND sets on the Intel BT controller.
        // Per Bluetooth 5.0 Core Spec, accepting a BLE connection terminates that
        // connectable advertising handle until IoctlStartMultiAdv is re-issued.
        public bool Rearm()
        {
            if (_lastSlots == null || _lastSlots.Count == 0) return false;
            try
            {
                if (_handle != INVALID_HANDLE_VALUE && _handle != IntPtr.Zero && _activeFids.Count > 0)
                {
                    uint ret;
                    int restarted = 0;
                    for (int i = 0; i < _activeFids.Count && i < _lastSlots.Count; i++)
                    {
                        ushort fid = _activeFids[i];
                        byte[] startIn = new byte[] { (byte)(fid & 0xFF), (byte)(fid >> 8), 0x00, 0x00 };
                        if (DeviceIoControl(_handle, IoctlStartMultiAdv, startIn, 4, null, 0, out ret, IntPtr.Zero))
                        {
                            restarted++;
                            continue;
                        }
                        // Fallback: reconfigure + start the slot cleanly.
                        byte[] fid2 = new byte[] { (byte)(fid & 0xFF), (byte)(fid >> 8) };
                        DeviceIoControl(_handle, IoctlStopMultiAdv, fid2, 2, null, 0, out ret, IntPtr.Zero);
                        DeviceIoControl(_handle, IoctlRemoveAdvConfig, fid2, 2, null, 0, out ret, IntPtr.Zero);
                        byte[] cfg = BuildSetAdvConfigExtend(fid, _lastSlots[i].AdvData, _lastSlots[i].ScanRspData, _lastIntervalUnits, _lastSlots[i].RandomMac);
                        if (DeviceIoControl(_handle, IoctlSetAdvConfigExtend, cfg, (uint)cfg.Length, null, 0, out ret, IntPtr.Zero) &&
                            DeviceIoControl(_handle, IoctlStartMultiAdv, startIn, 4, null, 0, out ret, IntPtr.Zero))
                        {
                            restarted++;
                        }
                    }
                    return restarted == _activeFids.Count;
                }
                StartSlots(new List<RawAdvSlot>(_lastSlots), _lastIntervalUnits);
                return true;
            }
            catch
            {
                return false;
            }
        }

        public void StopAll()
        {
            _lastSlots = null;
            if (_handle == INVALID_HANDLE_VALUE || _handle == IntPtr.Zero) return;
            var failures = new List<string>();
            for (int i = _activeFids.Count - 1; i >= 0; --i)
            {
                ushort fid = _activeFids[i];
                byte[] id = BitConverter.GetBytes(fid);
                uint ret;
                bool stopped = DeviceIoControl(_handle, IoctlStopMultiAdv, id, 2, null, 0, out ret, IntPtr.Zero);
                int stopError = stopped ? 0 : Marshal.GetLastWin32Error();
                bool removed = DeviceIoControl(_handle, IoctlRemoveAdvConfig, id, 2, null, 0, out ret, IntPtr.Zero);
                int removeError = removed ? 0 : Marshal.GetLastWin32Error();
                if (stopped || removed)
                    _activeFids.RemoveAt(i);
                else
                    failures.Add(string.Format("Intel slot 0x{0:X4} stop={1} remove={2}", fid, stopError, removeError));
            }
            // Keep ownership of failed slots so a retry really tries again.
            if (failures.Count != 0) throw new InvalidOperationException(string.Join(", ", failures));
            CloseHandle(_handle);
            _handle = INVALID_HANDLE_VALUE;
        }
    }

    // Opt-in dynamic loader for locally installed RealtekBTHuawei.dll on Realtek BT laptops.
    // Never bundles vendor binaries; only activates when explicitly selected by the user.
    internal sealed class RealtekDllAdv
    {
        [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
        private static extern IntPtr LoadLibraryW(string lpLibFileName);

        [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Ansi)]
        private static extern IntPtr GetProcAddress(IntPtr hModule, string procName);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool FreeLibrary(IntPtr hModule);

        [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
        private delegate int FnOpenDevice(out IntPtr handle);

        [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
        private delegate void FnCloseDevice(IntPtr handle);

        [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
        private delegate int FnSendAdv(byte instance, IntPtr handle, byte[] advData, int advLen, byte[] scanRsp, int scanRspLen);

        [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
        private delegate int FnCloseAdv(byte instance, IntPtr handle);

        private IntPtr _mod = IntPtr.Zero;
        private IntPtr _dev = new IntPtr(-1);
        private FnOpenDevice _open;
        private FnCloseDevice _close;
        private FnSendAdv _send;
        private FnCloseAdv _closeAdv;
        private readonly List<byte> _activeInstances = new List<byte>();

        public static string LocateDll(string explicitPath)
        {
            var candidates = new List<string>();
            if (!string.IsNullOrEmpty(explicitPath)) candidates.Add(explicitPath);
            string pf = Environment.GetFolderPath(Environment.SpecialFolder.ProgramFiles);
            string pfx86 = Environment.GetFolderPath(Environment.SpecialFolder.ProgramFilesX86);
            candidates.Add(Path.Combine(pf, "Huawei", "PCManager", "RealtekBTHuawei.dll"));
            candidates.Add(Path.Combine(pfx86, "Huawei", "PCManager", "RealtekBTHuawei.dll"));
            candidates.Add(Path.Combine(pf, "HONOR", "PCManager", "RealtekBTHuawei.dll"));
            candidates.Add(Path.Combine(pf, "HONOR", "TrustCircle", "RealtekBTHuawei.dll"));
            foreach (var p in candidates)
            {
                if (!string.IsNullOrEmpty(p) && File.Exists(p)) return p;
            }
            return "";
        }

        public Dictionary<string, object> StartSlots(string dllPath, List<RawAdvSlot> slots)
        {
            StopAll();
            string resolved = LocateDll(dllPath);
            if (string.IsNullOrEmpty(resolved))
            {
                throw new Exception("RealtekBTHuawei.dll not found on system (use -realtek-dll to specify path)");
            }
            _mod = LoadLibraryW(resolved);
            if (_mod == IntPtr.Zero)
            {
                throw new Exception("LoadLibraryW failed for " + resolved + ": win32=" + Marshal.GetLastWin32Error());
            }
            IntPtr pOpen = GetProcAddress(_mod, "RtkApplOpenDevice");
            IntPtr pClose = GetProcAddress(_mod, "RtkApplCloseDevice");
            IntPtr pSend = GetProcAddress(_mod, "RtkApplSendAdv");
            IntPtr pCloseAdv = GetProcAddress(_mod, "RtkApplCloseAdv");
            if (pOpen == IntPtr.Zero || pClose == IntPtr.Zero || pSend == IntPtr.Zero || pCloseAdv == IntPtr.Zero)
            {
                StopAll();
                throw new Exception("RealtekBTHuawei.dll missing required RtkAppl* exports");
            }
            _open = (FnOpenDevice)Marshal.GetDelegateForFunctionPointer(pOpen, typeof(FnOpenDevice));
            _close = (FnCloseDevice)Marshal.GetDelegateForFunctionPointer(pClose, typeof(FnCloseDevice));
            _send = (FnSendAdv)Marshal.GetDelegateForFunctionPointer(pSend, typeof(FnSendAdv));
            _closeAdv = (FnCloseAdv)Marshal.GetDelegateForFunctionPointer(pCloseAdv, typeof(FnCloseAdv));

            int rc = _open(out _dev);
            if (rc != 0 || _dev == IntPtr.Zero || _dev == new IntPtr(-1))
            {
                StopAll();
                throw new Exception("RtkApplOpenDevice failed: rc=" + rc);
            }

            var started = new List<string>();
            int count = Math.Min(slots.Count, 4);
            for (int i = 0; i < count; i++)
            {
                byte inst = (byte)(i + 1);
                var s = slots[i];
                byte[] adv = s.AdvData ?? new byte[0];
                byte[] sr = s.ScanRspData ?? new byte[0];
                rc = _send(inst, _dev, adv, adv.Length, sr, sr.Length);
                if (rc != 0)
                {
                    StopAll();
                    throw new Exception(string.Format("RtkApplSendAdv(inst={0}) failed: rc={1}", inst, rc));
                }
                _activeInstances.Add(inst);
                started.Add(string.Format("inst{0}(adv={1}B,sr={2}B)", inst, adv.Length, sr.Length));
            }
            return new Dictionary<string, object>
            {
                { "realtek_dll", resolved },
                { "realtek_slots", started }
            };
        }

        public void StopAll()
        {
            if (_dev != IntPtr.Zero && _dev != new IntPtr(-1))
            {
                if (_closeAdv != null)
                {
                    foreach (byte inst in _activeInstances)
                    {
                        try { _closeAdv(inst, _dev); } catch { }
                    }
                }
                _activeInstances.Clear();
                if (_close != null)
                {
                    try { _close(_dev); } catch { }
                }
                _dev = new IntPtr(-1);
            }
            else
            {
                _activeInstances.Clear();
            }
            if (_mod != IntPtr.Zero)
            {
                try { FreeLibrary(_mod); } catch { }
                _mod = IntPtr.Zero;
            }
            _open = null;
            _close = null;
            _send = null;
            _closeAdv = null;
        }
    }

    internal sealed class GattClientConn
    {
        public string ConnId;
        public ulong Address;
        public BluetoothLEDevice Device;
        public GattDeviceService Service;
        public GattCharacteristic WriteChar;
        public GattCharacteristic NotifyChar;
        public GattSession Session;
        public int Mtu = 23;
        public readonly object WriteLock = new object();

        public void Close()
        {
            try
            {
                if (NotifyChar != null)
                {
                    NotifyChar.ValueChanged -= null;
                }
            }
            catch { }
            try { if (Service != null) Service.Dispose(); } catch { }
            try { if (Session != null) Session.Dispose(); } catch { }
            try { if (Device != null) Device.Dispose(); } catch { }
            NotifyChar = null;
            WriteChar = null;
            Service = null;
            Session = null;
            Device = null;
        }
    }

    internal class Program
    {
        private static readonly Guid ServiceUuidFe35 = new Guid("0000FE35-0000-1000-8000-00805F9B34FB");
        private static readonly Guid CharUuid2A00 = new Guid("00002A00-0000-1000-8000-00805F9B34FB");
        private static readonly Guid CharUuid2A01 = new Guid("00002A01-0000-1000-8000-00805F9B34FB");
        private static readonly Guid CharUuid2A02 = new Guid("00002A02-0000-1000-8000-00805F9B34FB");
        private static readonly Guid CharUuid2A03 = new Guid("00002A03-0000-1000-8000-00805F9B34FB");

        private static readonly object StdoutLock = new object();
        private static readonly JavaScriptSerializer Json = new JavaScriptSerializer { MaxJsonLength = 16 * 1024 * 1024 };

        // BLE Advertising + GATT Server state
        private static readonly object AdvLock = new object();
        private static GattServiceProvider _gattProvider;
        // Guarded by AdvLock. A non-discoverable registration can leave the
        // reported advertisement status at Created or at the previous Started.
        private static bool _gattRegistered;
        private static GattLocalCharacteristic _char2A00;
        private static GattLocalCharacteristic _char2A01;
        private static GattLocalCharacteristic _char2A02;
        private static GattLocalCharacteristic _char2A03;
        private static readonly ConcurrentDictionary<string, GattSubscribedClient> _subscribedClients = new ConcurrentDictionary<string, GattSubscribedClient>();
        private static readonly List<BluetoothLEAdvertisementPublisher> _advPublishers = new List<BluetoothLEAdvertisementPublisher>();
        private static readonly IntelIoctlAdv _intelAdv = new IntelIoctlAdv();
        private static readonly RealtekDllAdv _realtekAdv = new RealtekDllAdv();
        private static string _activeBackend = "winrt";

        // BLE Scanner state
        private static readonly object ScanLock = new object();
        private static volatile BluetoothLEAdvertisementWatcher _watcher;
        private static bool _scanEmitAll;
        private static readonly ConcurrentDictionary<ulong, long> _recentMatchedAddrs = new ConcurrentDictionary<ulong, long>();

        // BLE GATT Client connections
        private static readonly ConcurrentDictionary<string, GattClientConn> _gattClients = new ConcurrentDictionary<string, GattClientConn>();
        private static int _nextConnId = 0;

        // Wi-Fi Direct Legacy AP GO state
        private static readonly object P2pLock = new object();
        private static WiFiDirectAdvertisementPublisher _p2pPub;
        private static WiFiDirectConnectionListener _p2pListener;
        private static readonly List<WiFiDirectDevice> _p2pDevices = new List<WiFiDirectDevice>();

        static void Main(string[] args)
        {
            Console.InputEncoding = new UTF8Encoding(false);
            Console.OutputEncoding = new UTF8Encoding(false);

            AppDomain.CurrentDomain.ProcessExit += (s, e) => { try { CleanupAll(); } catch { } };
            Console.CancelKeyPress += (s, e) => { try { CleanupAll(); } catch { } };

            EmitEvent("ready", new Dictionary<string, object> { { "pid", System.Diagnostics.Process.GetCurrentProcess().Id } });

            var readJson = new JavaScriptSerializer { MaxJsonLength = 16 * 1024 * 1024 };
            string line;
            while ((line = Console.ReadLine()) != null)
            {
                line = line.Trim();
                if (line.Length == 0) continue;

                Dictionary<string, object> req;
                try
                {
                    req = readJson.Deserialize<Dictionary<string, object>>(line);
                }
                catch (Exception ex)
                {
                    EmitResp("", false, null, "bad json: " + ex.Message);
                    continue;
                }
                if (req == null) continue;

                string id = GetStr(req, "id", "");
                string cmd = GetStr(req, "cmd", "");

                if (cmd == "quit")
                {
                    CleanupAll();
                    EmitResp(id, true, new Dictionary<string, object> { { "bye", true } }, null);
                    return;
                }

                // Dispatch on thread pool so long ops (e.g. gatt_client_connect, p2p_start) don't block other commands.
                ThreadPool.QueueUserWorkItem(_ => HandleCommand(id, cmd, req));
            }

            CleanupAll();
        }

        private static void HandleCommand(string id, string cmd, Dictionary<string, object> req)
        {
            try
            {
                object data;
                switch (cmd)
                {
                    case "info":
                        data = CmdInfo();
                        break;
                    case "adv_start":
                        data = CmdAdvStart(req);
                        break;
                    case "adv_stop":
                        data = CmdAdvStop(req);
                        break;
                    case "adv_rearm":
                        data = CmdAdvRearm();
                        break;
                    case "scan_start":
                        data = CmdScanStart(req);
                        break;
                    case "scan_stop":
                        data = CmdScanStop();
                        break;
                    case "gatt_server_notify":
                        data = CmdGattServerNotify(req);
                        break;
                    case "gatt_client_connect":
                        data = CmdGattClientConnect(req);
                        break;
                    case "gatt_client_write":
                        data = CmdGattClientWrite(req);
                        break;
                    case "gatt_client_disconnect":
                        data = CmdGattClientDisconnect(req);
                        break;
                    case "p2p_start":
                        data = CmdP2pStart(req);
                        break;
                    case "p2p_stop":
                        data = CmdP2pStop();
                        break;
                    default:
                        EmitResp(id, false, null, "unknown command: " + cmd);
                        return;
                }
                EmitResp(id, true, data, null);
            }
            catch (Exception ex)
            {
                EmitResp(id, false, null, ex.GetType().Name + ": " + ex.Message);
            }
        }

        // ------------------------------------------------------------------ info

        // Follow the *default* radio interface to its PnP node. A second dongle
        // or an installed OEM DLL says nothing about the active controller.
        private sealed class RadioDetails
        {
            public string Name = "", Driver = "", Vendor = "", Hardware = "";

            public static RadioDetails Read(BluetoothAdapter adapter)
            {
                var radio = new RadioDetails();
                if (adapter == null) return radio;
                try
                {
                    const string property = "System.Devices.DeviceInstanceId";
                    var device = WaitOp(DeviceInformation.CreateFromIdAsync(adapter.DeviceId, new[] { property }), 1500);
                    if (device == null) return radio;
                    radio.Name = device.Name;
                    object instance;
                    if (!device.Properties.TryGetValue(property, out instance) || !(instance is string)) return radio;
                    string id = (string)instance;
                    // Keep the model ID, never the per-device serial.
                    string[] parts = id.Split('\\');
                    if (parts.Length < 2) return radio;
                    radio.Hardware = parts[0] + "\\" + parts[1];
                    using (var node = Registry.LocalMachine.OpenSubKey(@"SYSTEM\CurrentControlSet\Enum\" + id))
                    {
                        if (node == null) return radio;
                        string path = node.GetValue("Driver") as string;
                        if (string.IsNullOrEmpty(path)) return radio;
                        using (var driver = Registry.LocalMachine.OpenSubKey(@"SYSTEM\CurrentControlSet\Control\Class\" + path))
                        {
                            if (driver == null) return radio;
                            radio.Driver = driver.GetValue("DriverVersion", "") as string;
                            radio.Name = driver.GetValue("DriverDesc", radio.Name) as string;
                            string provider = (string)driver.GetValue("ProviderName", "");
                            string label = (provider + " " + radio.Name).ToUpperInvariant();
                            string hw = radio.Hardware.ToUpperInvariant();
                            if (hw.StartsWith(@"USB\VID_8087") || label.Contains("INTEL")) radio.Vendor = "Intel";
                            else if (hw.StartsWith(@"USB\VID_0BDA") || label.Contains("REALTEK")) radio.Vendor = "Realtek";
                            else if (hw.StartsWith(@"USB\VID_0E8D") || label.Contains("MEDIATEK")) radio.Vendor = "MediaTek";
                            else if (label.Contains("QUALCOMM") || label.Contains("ATHEROS")) radio.Vendor = "Qualcomm";
                            else if (label.Contains("BROADCOM")) radio.Vendor = "Broadcom";
                            else radio.Vendor = provider;
                        }
                    }
                }
                catch { } // PnP metadata is optional for WinRT.
                return radio;
            }
        }

        private static Dictionary<string, object> CmdInfo()
        {
            string btMac = "";
            bool extAdv = false;
            bool peripheral = false;
            var radio = new RadioDetails();
            try
            {
                var adapter = WaitOp(BluetoothAdapter.GetDefaultAsync(), 3000);
                if (adapter != null)
                {
                    btMac = FormatMac(adapter.BluetoothAddress, true);
                    peripheral = adapter.IsPeripheralRoleSupported;
                    radio = RadioDetails.Read(adapter);
                    extAdv = adapter.IsExtendedAdvertisingSupported;
                }
            }
            catch { }

            int ch, freq;
            WlanNative.GetCurrentChannelAndFreq(out ch, out freq);

            string p2pMac, p2pIp;
            FindP2pAdapter(out p2pMac, out p2pIp);

            string intelVendor = "";
            uint intelApiVer = 0;
            string intelPath = "";
            bool intelAvail = false;
            try { intelAvail = IntelIoctlAdv.Probe(out intelVendor, out intelApiVer, out intelPath); } catch { }

            string rtkPath = "";
            try { rtkPath = RealtekDllAdv.LocateDll(""); } catch { }

            return new Dictionary<string, object>
            {
                { "bt_mac", btMac },
                { "radio_name", radio.Name },
                { "radio_vendor", radio.Vendor },
                { "radio_driver", radio.Driver },
                { "radio_hardware", radio.Hardware },
                { "ext_adv_supported", extAdv },
                { "peripheral_supported", peripheral },
                { "wifi_channel", ch },
                { "wifi_freq", freq },
                { "p2p_mac", p2pMac },
                { "p2p_ip", p2pIp },
                { "hostname", Environment.MachineName },
                { "intel_ioctl_available", intelAvail },
                { "intel_ioctl_vendor", intelVendor },
                { "intel_api_ver", (int)intelApiVer },
                { "realtek_dll_available", !string.IsNullOrEmpty(rtkPath) },
                { "realtek_dll_path", rtkPath },
                { "active_backend", _activeBackend }
            };
        }

        // ------------------------------------------------------------------ BLE Adv + GATT Server

        private static byte[] BuildRawAdvInd(ushort companyId, byte[] mfgData, bool includeFlags)
        {
            if (mfgData == null || mfgData.Length == 0) return new byte[0];
            int mfgLen = 4 + mfgData.Length; // [len, 0xFF, cidLo, cidHi, mfgData...]
            bool addFlags = includeFlags && (3 + mfgLen <= 31);
            byte[] outBuf = new byte[(addFlags ? 3 : 0) + mfgLen];
            int off = 0;
            if (addFlags)
            {
                outBuf[0] = 0x02;
                outBuf[1] = 0x01;
                outBuf[2] = 0x06; // LE General Discoverable + BR/EDR Not Supported
                off = 3;
            }
            outBuf[off] = (byte)(3 + mfgData.Length);
            outBuf[off + 1] = 0xFF;
            outBuf[off + 2] = (byte)(companyId & 0xFF);
            outBuf[off + 3] = (byte)((companyId >> 8) & 0xFF);
            System.Buffer.BlockCopy(mfgData, 0, outBuf, off + 4, mfgData.Length);
            return outBuf;
        }

        private static byte[] BuildRawScanRsp(ushort svcUuid, byte[] svcData)
        {
            if (svcData == null || svcData.Length == 0) return null;
            byte[] outBuf = new byte[4 + svcData.Length]; // [len, 0x16, uuidLo, uuidHi, svcData...]
            outBuf[0] = (byte)(3 + svcData.Length);
            outBuf[1] = 0x16;
            outBuf[2] = (byte)(svcUuid & 0xFF);
            outBuf[3] = (byte)((svcUuid >> 8) & 0xFF);
            System.Buffer.BlockCopy(svcData, 0, outBuf, 4, svcData.Length);
            return outBuf;
        }

        private static List<RawAdvSlot> ParseOemSlots(Dictionary<string, object> req, int defaultCompany, int defaultSvcUuid, byte[] defaultMfg, byte[] defaultSvc, byte[] secMfg, byte[] secSvc, bool includeFlags)
        {
            var slots = new List<RawAdvSlot>();
            object rawObj;
            if (req.TryGetValue("slots", out rawObj) && rawObj is System.Collections.IEnumerable && !(rawObj is string))
            {
                foreach (var item in (System.Collections.IEnumerable)rawObj)
                {
                    var d = item as Dictionary<string, object>;
                    if (d == null) continue;
                    byte[] rawAdv = GetBytes(d, "raw_adv");
                    byte[] rawSr = GetBytes(d, "raw_scan_rsp");
                    byte[] rndMac = GetBytes(d, "random_mac");
                    if (rawAdv == null || rawAdv.Length == 0)
                    {
                        int cid = GetInt(d, "mfg_company", defaultCompany);
                        byte[] md = GetBytes(d, "mfg_data");
                        bool incF = GetBool(d, "include_flags", includeFlags);
                        rawAdv = BuildRawAdvInd((ushort)cid, md, incF);
                    }
                    if (rawSr == null || rawSr.Length == 0)
                    {
                        int su = GetInt(d, "svc_uuid", defaultSvcUuid);
                        byte[] sd = GetBytes(d, "svc_data");
                        rawSr = BuildRawScanRsp((ushort)su, sd);
                    }
                    if (rawAdv != null && rawAdv.Length > 0)
                    {
                        slots.Add(new RawAdvSlot { AdvData = rawAdv, ScanRspData = rawSr, RandomMac = rndMac });
                    }
                }
            }
            if (slots.Count == 0 && defaultMfg != null && defaultMfg.Length > 0)
            {
                slots.Add(new RawAdvSlot
                {
                    AdvData = BuildRawAdvInd((ushort)defaultCompany, defaultMfg, includeFlags),
                    ScanRspData = BuildRawScanRsp((ushort)defaultSvcUuid, defaultSvc)
                });
                if (secMfg != null && secMfg.Length > 0)
                {
                    slots.Add(new RawAdvSlot
                    {
                        AdvData = BuildRawAdvInd((ushort)defaultCompany, secMfg, includeFlags),
                        ScanRspData = BuildRawScanRsp((ushort)defaultSvcUuid, secSvc)
                    });
                }
            }
            return slots;
        }

        private static Dictionary<string, object> CmdAdvStart(Dictionary<string, object> req)
        {
            string backend = GetStr(req, "backend", "winrt").ToLowerInvariant();
            string realtekDll = GetStr(req, "realtek_dll", "");
            bool includeFlags = GetBool(req, "include_flags", true);
            int intervalUnits = GetInt(req, "interval_units", 0x50); // 50ms default (80 * 0.625ms)
            int companyId = GetInt(req, "mfg_company", 0x027D);
            byte[] mfgData = GetBytes(req, "mfg_data");
            byte[] extMfgData = GetBytes(req, "ext_mfg_data");
            int svcUuid = GetInt(req, "svc_uuid", 0xFE35);
            byte[] svcData = GetBytes(req, "svc_data");
            byte[] singleSvcData = GetBytes(req, "single_svc_data");
            byte[] gattSvcData = GetBytes(req, "gatt_service_data");
            byte[] secMfgData = GetBytes(req, "sec_mfg_data");
            byte[] secSvcData = GetBytes(req, "sec_svc_data");
            bool useExtended = GetBool(req, "use_extended", false);
            bool singleLegacy = GetBool(req, "single_legacy", false);
            bool dualLegacy = GetBool(req, "dual_legacy", true);
            bool mfgLegacy = req.ContainsKey("mfg_legacy") ? GetBool(req, "mfg_legacy", true) : dualLegacy;
            bool svcLegacy = req.ContainsKey("svc_legacy") ? GetBool(req, "svc_legacy", true) : (dualLegacy && (gattSvcData == null || gattSvcData.Length == 0));
            bool enableGatt = GetBool(req, "gatt_server", true);

            var result = new Dictionary<string, object>();

            lock (AdvLock)
            {
                StopAdvertisingLocked(false);

                string effectiveBackend = backend;
                var oemSlots = ParseOemSlots(req, companyId, svcUuid, mfgData, svcData, secMfgData, secSvcData, includeFlags);

                if (backend == "auto-oem")
                {
                    string v, p;
                    uint api;
                    if (IntelIoctlAdv.Probe(out v, out api, out p))
                    {
                        effectiveBackend = "intel-ioctl";
                    }
                    else if (!string.IsNullOrEmpty(RealtekDllAdv.LocateDll(realtekDll)) &&
                        RadioDetails.Read(WaitOp(BluetoothAdapter.GetDefaultAsync(), 3000)).Vendor == "Realtek")
                    {
                        effectiveBackend = "realtek-dll";
                    }
                    else
                    {
                        effectiveBackend = "winrt";
                        result["fallback_reason"] = "no OEM BT multi-adv driver detected";
                    }
                }

                bool isOemBackend = effectiveBackend == "intel-ioctl" || effectiveBackend == "realtek-dll";
                // For OEM backends, keep WinRT GattServiceProvider connectable (registers 0xFE35
                // ATT database for incoming phone connections on the Public BT MAC) while
                // defaulting IsDiscoverable=false so WinRT doesn't fight the OEM ADV_IND.
                bool gattDiscoverable = req.ContainsKey("gatt_discoverable")
                    ? GetBool(req, "gatt_discoverable", !isOemBackend)
                    : !isOemBackend;

                if (enableGatt)
                {
                    EnsureGattServerLocked();
                    if (_gattProvider != null)
                    {
                        try
                        {
                            var advParams = new GattServiceProviderAdvertisingParameters
                            {
                                IsConnectable = true,
                                IsDiscoverable = gattDiscoverable
                            };
                            if (!isOemBackend && gattSvcData != null && gattSvcData.Length > 0)
                            {
                                advParams.ServiceData = ToBuf(gattSvcData);
                            }
                            var startedEv = new ManualResetEventSlim(false);
                            TypedEventHandler<GattServiceProvider, GattServiceProviderAdvertisementStatusChangedEventArgs> h = (s, e) =>
                            {
                                if (e.Status == GattServiceProviderAdvertisementStatus.Started)
                                {
                                    startedEv.Set();
                                }
                            };
                            _gattProvider.AdvertisementStatusChanged += h;
                            try
                            {
                                _gattProvider.StartAdvertising(advParams);
                                _gattRegistered = true;
                                if (gattDiscoverable) startedEv.Wait(1200);
                            }
                            finally
                            {
                                _gattProvider.AdvertisementStatusChanged -= h;
                            }
                            result["gatt_status"] = gattDiscoverable ? _gattProvider.AdvertisementStatus.ToString() : "Registered";
                            result["gatt_discoverable"] = gattDiscoverable;
                            if (!isOemBackend && gattSvcData != null && gattSvcData.Length > 0)
                            {
                                result["gatt_svc_len"] = gattSvcData.Length;
                            }
                        }
                        catch (Exception ex)
                        {
                            result["gatt_error"] = ex.Message;
                        }
                    }
                }

                if (effectiveBackend == "intel-ioctl")
                {
                    var intelRes = _intelAdv.StartSlots(oemSlots, (ushort)intervalUnits);
                    foreach (var kv in intelRes) result[kv.Key] = kv.Value;
                    _activeBackend = "intel-ioctl";
                    result["backend_used"] = "intel-ioctl";
                    return result;
                }
                if (effectiveBackend == "realtek-dll")
                {
                    var rtkRes = _realtekAdv.StartSlots(realtekDll, oemSlots);
                    foreach (var kv in rtkRes) result[kv.Key] = kv.Value;
                    _activeBackend = "realtek-dll";
                    result["backend_used"] = "realtek-dll";
                    return result;
                }

                _activeBackend = "winrt";
                result["backend_used"] = "winrt";

                byte[] svcSection = null;
                if (svcData != null && svcData.Length > 0)
                {
                    svcSection = new byte[2 + svcData.Length];
                    svcSection[0] = (byte)(svcUuid & 0xFF);
                    svcSection[1] = (byte)((svcUuid >> 8) & 0xFF);
                    System.Buffer.BlockCopy(svcData, 0, svcSection, 2, svcData.Length);
                }

                if (singleLegacy && mfgData != null && mfgData.Length > 0)
                {
                    object compatibility;
                    req.TryGetValue("compatibility", out compatibility);
                    var extra = compatibility as System.Collections.IEnumerable;
                    byte[] sData = (singleSvcData != null && singleSvcData.Length > 0) ? singleSvcData : svcData;
                    BluetoothLEAdvertisementPublisher primary = null;
                    try
                    {
                        primary = MakePublisher((ushort)companyId, (ushort)svcUuid, mfgData, sData, false);
                        result["single_status"] = StartPublisherLocked(primary, "single");
                    }
                    catch (Exception)
                    {
                        if (extra == null) throw;
                        result["single_status"] = "Unavailable";
                    }
                    if (extra != null && !result["single_status"].ToString().StartsWith("Started("))
                    {
                        // Some stacks reject custom 0x16 alongside manufacturer data.
                        // GATT still publishes the device name independently.
                        if (primary != null) DiscardPublisherLocked(primary);
                        primary = MakePublisher((ushort)companyId, (ushort)svcUuid, mfgData, null, false);
                        result["single_status"] = StartPublisherLocked(primary, "single");
                    }
                    if (extra != null && result["single_status"].ToString().StartsWith("Started("))
                        result["supplemental"] = StartSupplementalLocked(extra, (ushort)companyId, (ushort)svcUuid);
                }

                if (mfgLegacy && mfgData != null && mfgData.Length > 0)
                {
                    var pubMfg = new BluetoothLEAdvertisementPublisher();
                    pubMfg.Advertisement.ManufacturerData.Add(new BluetoothLEManufacturerData((ushort)companyId, ToBuf(mfgData)));
                    result["mfg_status"] = StartPublisherLocked(pubMfg, "mfg");
                }
                if (svcLegacy && svcSection != null && svcSection.Length > 0)
                {
                    var pubSvc = new BluetoothLEAdvertisementPublisher();
                    pubSvc.Advertisement.DataSections.Add(new BluetoothLEAdvertisementDataSection(0x16, ToBuf(svcSection)));
                    result["svc_status"] = StartPublisherLocked(pubSvc, "svc");
                }

                byte[] effExtMfg = (extMfgData != null && extMfgData.Length > 0) ? extMfgData : mfgData;
                if (useExtended && ((effExtMfg != null && effExtMfg.Length > 0) || (svcSection != null && svcSection.Length > 0)))
                {
                    var pubExt = new BluetoothLEAdvertisementPublisher();
                    pubExt.UseExtendedAdvertisement = true;
                    if (effExtMfg != null && effExtMfg.Length > 0)
                        pubExt.Advertisement.ManufacturerData.Add(new BluetoothLEManufacturerData((ushort)companyId, ToBuf(effExtMfg)));
                    if (svcSection != null && svcSection.Length > 0)
                        pubExt.Advertisement.DataSections.Add(new BluetoothLEAdvertisementDataSection(0x16, ToBuf(svcSection)));
                    result["ext_status"] = StartPublisherLocked(pubExt, "ext");
                }

                if (secMfgData != null && secMfgData.Length > 0)
                {
                    var pubSecMfg = new BluetoothLEAdvertisementPublisher();
                    pubSecMfg.Advertisement.ManufacturerData.Add(new BluetoothLEManufacturerData((ushort)companyId, ToBuf(secMfgData)));
                    result["sec_mfg_status"] = StartPublisherLocked(pubSecMfg, "sec_mfg");
                }
                if (secSvcData != null && secSvcData.Length > 0)
                {
                    byte[] secSvcSection = new byte[2 + secSvcData.Length];
                    secSvcSection[0] = (byte)(svcUuid & 0xFF);
                    secSvcSection[1] = (byte)((svcUuid >> 8) & 0xFF);
                    System.Buffer.BlockCopy(secSvcData, 0, secSvcSection, 2, secSvcData.Length);
                    var pubSecSvc = new BluetoothLEAdvertisementPublisher();
                    pubSecSvc.Advertisement.DataSections.Add(new BluetoothLEAdvertisementDataSection(0x16, ToBuf(secSvcSection)));
                    result["sec_svc_status"] = StartPublisherLocked(pubSecSvc, "sec_svc");
                }
            }

            return result;
        }

        private static BluetoothLEAdvertisementPublisher MakePublisher(
            ushort company, ushort service, byte[] mfg, byte[] svc, bool extended)
        {
            var publisher = new BluetoothLEAdvertisementPublisher();
            if (extended) publisher.UseExtendedAdvertisement = true;
            if (mfg != null && mfg.Length > 0)
                publisher.Advertisement.ManufacturerData.Add(new BluetoothLEManufacturerData(company, ToBuf(mfg)));
            if (svc != null && svc.Length > 0)
            {
                var data = new byte[svc.Length + 2];
                data[0] = (byte)service;
                data[1] = (byte)(service >> 8);
                System.Buffer.BlockCopy(svc, 0, data, 2, svc.Length);
                publisher.Advertisement.DataSections.Add(new BluetoothLEAdvertisementDataSection(0x16, ToBuf(data)));
            }
            return publisher;
        }

        private static void DiscardPublisherLocked(BluetoothLEAdvertisementPublisher publisher)
        {
            // Keep failed stops in the owned list for the next cleanup.
            try { StopPublisher(publisher); _advPublishers.Remove(publisher); } catch { }
        }

        // Best effort. Never stop the existing GATT or primary legacy publisher
        // because an adapter has no free advertising sets or rejects BLE 5.
        private static Dictionary<string, string> StartSupplementalLocked(
            System.Collections.IEnumerable requests, ushort company, ushort service)
        {
            var states = new Dictionary<string, string>();
            var active = new HashSet<string>();
            bool combinedCorrelation = false;
            foreach (var item in requests)
            {
                var row = item as Dictionary<string, object>;
                if (row == null) continue;
                string group = GetStr(row, "group", "");
                if (active.Contains(group) || (group == "summary" && combinedCorrelation)) continue;
                bool extended = GetBool(row, "extended", false);
                string key = group + (extended ? "_ext" : "_legacy");
                BluetoothLEAdvertisementPublisher publisher = null;
                try
                {
                    publisher = MakePublisher(company, service, GetBytes(row, "manufacturer"),
                        GetBytes(row, "service"), extended);
                    string status = StartPublisherLocked(publisher, key, 700);
                    states[key] = status;
                    if (status.StartsWith("Started("))
                    {
                        active.Add(group);
                        if (group == "correlation" && extended) combinedCorrelation = true;
                        continue;
                    }
                }
                catch (Exception ex) { states[key] = "Unavailable(" + ex.GetType().Name + ")"; }
                if (publisher != null) DiscardPublisherLocked(publisher);
            }
            return states;
        }

        private static string StartPublisherLocked(BluetoothLEAdvertisementPublisher pub, string tag, int waitMs = 1500)
        {
            var done = new ManualResetEventSlim(false);
            string finalStatus = "Created";
            pub.StatusChanged += (s, e) =>
            {
                finalStatus = e.Status + "(" + e.Error + ")";
                if (e.Status == BluetoothLEAdvertisementPublisherStatus.Started ||
                    e.Status == BluetoothLEAdvertisementPublisherStatus.Aborted)
                {
                    done.Set();
                }
                EmitEvent("adv_status", new Dictionary<string, object>
                {
                    { "tag", tag },
                    { "status", e.Status.ToString() },
                    { "error", e.Error.ToString() }
                });
            };
            pub.Start();
            done.Wait(waitMs);
            _advPublishers.Add(pub);
            return finalStatus;
        }

        private static void EnsureGattServerLocked()
        {
            if (_gattProvider != null) return;

            var createRes = WaitOp(GattServiceProvider.CreateAsync(ServiceUuidFe35), 5000);
            if (createRes == null || createRes.Error != BluetoothError.Success)
            {
                throw new Exception("GattServiceProvider.CreateAsync failed: " + (createRes != null ? createRes.Error.ToString() : "null"));
            }

            _gattProvider = createRes.ServiceProvider;
            _gattProvider.AdvertisementStatusChanged += (s, e) =>
            {
                EmitEvent("gatt_adv_status", new Dictionary<string, object>
                {
                    { "status", e.Status.ToString() },
                    { "error", e.Error.ToString() }
                });
            };

            var writeParams = new GattLocalCharacteristicParameters
            {
                CharacteristicProperties = GattCharacteristicProperties.Read | GattCharacteristicProperties.Write | GattCharacteristicProperties.WriteWithoutResponse,
                ReadProtectionLevel = GattProtectionLevel.Plain,
                WriteProtectionLevel = GattProtectionLevel.Plain
            };
            var notifyParams = new GattLocalCharacteristicParameters
            {
                CharacteristicProperties = GattCharacteristicProperties.Read | GattCharacteristicProperties.Write | GattCharacteristicProperties.Notify | GattCharacteristicProperties.Indicate,
                ReadProtectionLevel = GattProtectionLevel.Plain,
                WriteProtectionLevel = GattProtectionLevel.Plain
            };

            var r0 = WaitOp(_gattProvider.Service.CreateCharacteristicAsync(CharUuid2A00, writeParams), 5000);
            var r1 = WaitOp(_gattProvider.Service.CreateCharacteristicAsync(CharUuid2A01, notifyParams), 5000);
            var r2 = WaitOp(_gattProvider.Service.CreateCharacteristicAsync(CharUuid2A02, writeParams), 5000);
            var r3 = WaitOp(_gattProvider.Service.CreateCharacteristicAsync(CharUuid2A03, notifyParams), 5000);

            if (r0.Error != BluetoothError.Success || r1.Error != BluetoothError.Success)
            {
                throw new Exception("CreateCharacteristic failed: 2A00=" + r0.Error + " 2A01=" + r1.Error);
            }

            _char2A00 = r0.Characteristic;
            _char2A01 = r1.Characteristic;
            _char2A02 = r2.Error == BluetoothError.Success ? r2.Characteristic : null;
            _char2A03 = r3.Error == BluetoothError.Success ? r3.Characteristic : null;

            HookWriteChar(_char2A00, "2A00");
            if (_char2A02 != null) HookWriteChar(_char2A02, "2A02");
            HookNotifyChar(_char2A01, "2A01");
            if (_char2A03 != null) HookNotifyChar(_char2A03, "2A03");
        }

        private static void HookWriteChar(GattLocalCharacteristic ch, string shortUuid)
        {
            ch.WriteRequested += (sender, args) =>
            {
                var deferral = args.GetDeferral();
                try
                {
                    var req = WaitOp(args.GetRequestAsync(), 3000);
                    if (req != null)
                    {
                        byte[] bytes = FromBuf(req.Value);
                        string devId = args.Session != null && args.Session.DeviceId != null ? args.Session.DeviceId.Id : "";
                        int mtu = args.Session != null ? (int)args.Session.MaxPduSize : 23;
                        if (req.Option == GattWriteOption.WriteWithResponse)
                        {
                            req.Respond();
                        }
                        EmitEvent("gatt_server_write", new Dictionary<string, object>
                        {
                            { "device_id", devId },
                            { "char", shortUuid },
                            { "mtu", mtu },
                            { "data", Convert.ToBase64String(bytes) }
                        });
                    }
                }
                catch (Exception ex)
                {
                    EmitEvent("log", new Dictionary<string, object> { { "msg", "WriteRequested err: " + ex.Message } });
                }
                finally
                {
                    deferral.Complete();
                }
            };
        }

        private static void HookNotifyChar(GattLocalCharacteristic ch, string shortUuid)
        {
            ch.ReadRequested += (sender, args) =>
            {
                var deferral = args.GetDeferral();
                try
                {
                    var req = WaitOp(args.GetRequestAsync(), 2000);
                    if (req != null) req.RespondWithValue(ToBuf(new byte[0]));
                }
                catch { }
                finally { deferral.Complete(); }
            };

            ch.SubscribedClientsChanged += (sender, obj) =>
            {
                try
                {
                    var current = new HashSet<string>();
                    foreach (var client in sender.SubscribedClients)
                    {
                        string devId = client.Session != null && client.Session.DeviceId != null ? client.Session.DeviceId.Id : "";
                        if (string.IsNullOrEmpty(devId)) continue;
                        current.Add(devId);
                        int mtu = client.Session != null ? (int)client.Session.MaxPduSize : 23;
                        bool isNew = !_subscribedClients.ContainsKey(devId);
                        _subscribedClients[devId] = client;
                        if (isNew)
                        {
                            EmitEvent("gatt_server_connect", new Dictionary<string, object>
                            {
                                { "device_id", devId },
                                { "char", shortUuid },
                                { "mtu", mtu }
                            });
                            // Accepting a BLE connection terminates the connectable advertising handle on Intel BT.
                            // Re-arm asynchronously so the PC remains discoverable for retries and other devices.
                            ScheduleIntelRearm(400);
                        }
                    }
                    foreach (var oldId in _subscribedClients.Keys.ToList())
                    {
                        if (!current.Contains(oldId))
                        {
                            GattSubscribedClient removed;
                            if (_subscribedClients.TryRemove(oldId, out removed))
                            {
                                EmitEvent("gatt_server_disconnect", new Dictionary<string, object>
                                {
                                    { "device_id", oldId },
                                    { "char", shortUuid }
                                });
                                ScheduleIntelRearm(200);
                            }
                        }
                    }
                }
                catch (Exception ex)
                {
                    EmitEvent("log", new Dictionary<string, object> { { "msg", "SubscribedClientsChanged err: " + ex.Message } });
                }
            };
        }

        private static void ScheduleIntelRearm(int delayMs)
        {
            ThreadPool.QueueUserWorkItem(_ =>
            {
                try
                {
                    if (delayMs > 0) Thread.Sleep(delayMs);
                    bool ok = false;
                    lock (AdvLock)
                    {
                        if (_activeBackend == "intel-ioctl" && _intelAdv.IsActive)
                        {
                            ok = _intelAdv.Rearm();
                        }
                    }
                    if (ok)
                    {
                        EmitEvent("log", new Dictionary<string, object> { { "msg", "intel-ioctl BLE adv re-armed after GATT event" } });
                    }
                }
                catch { }
            });
        }

        private static Dictionary<string, object> CmdAdvRearm()
        {
            bool ok = false;
            lock (AdvLock)
            {
                if (_activeBackend == "intel-ioctl" && _intelAdv.IsActive)
                {
                    ok = _intelAdv.Rearm();
                }
            }
            return new Dictionary<string, object> { { "rearmed", ok } };
        }

        private static Dictionary<string, object> CmdAdvStop(Dictionary<string, object> req)
        {
            bool keepGatt = GetBool(req, "keep_gatt", false);
            lock (AdvLock)
            {
                StopAdvertisingLocked(keepGatt);
            }
            return new Dictionary<string, object> { { "stopped", true } };
        }

        private static void StopPublisher(BluetoothLEAdvertisementPublisher p)
        {
            var state = p.Status;
            if (state == BluetoothLEAdvertisementPublisherStatus.Stopped ||
                state == BluetoothLEAdvertisementPublisherStatus.Aborted ||
                state == BluetoothLEAdvertisementPublisherStatus.Created) return;
            if (state != BluetoothLEAdvertisementPublisherStatus.Stopping) p.Stop();
            // Windows may still return Started immediately after Stop.
            for (int i = 0; i < 30; ++i)
            {
                state = p.Status;
                if (state == BluetoothLEAdvertisementPublisherStatus.Stopped ||
                    state == BluetoothLEAdvertisementPublisherStatus.Aborted) return;
                Thread.Sleep(15);
            }
            state = p.Status;
            if (state != BluetoothLEAdvertisementPublisherStatus.Stopped &&
                state != BluetoothLEAdvertisementPublisherStatus.Aborted)
                throw new InvalidOperationException("publisher status " + state);
        }

        private static void StopAdvertisingLocked(bool keepGatt)
        {
            var failures = new List<string>();
            try { _intelAdv.StopAll(); } catch (Exception e) { failures.Add("Intel: " + e.Message); }
            try { _realtekAdv.StopAll(); } catch (Exception e) { failures.Add("Realtek: " + e.Message); }
            for (int i = _advPublishers.Count - 1; i >= 0; --i)
            {
                try { StopPublisher(_advPublishers[i]); _advPublishers.RemoveAt(i); }
                catch (Exception e) { failures.Add("WinRT publisher " + i + ": " + e.Message); }
            }
            if (!keepGatt && _gattRegistered)
            {
                try
                {
                    _gattProvider.StopAdvertising();
                    _gattRegistered = false;
                }
                catch (Exception e)
                {
                    failures.Add(string.Format("GATT 0x{0:X8}: {1}", e.HResult, e.Message));
                }
            }
            if (failures.Count != 0)
                throw new InvalidOperationException("Cannot confirm Bluetooth advertising stopped: " + string.Join("; ", failures));
            _activeBackend = "none";
        }

        private static Dictionary<string, object> CmdGattServerNotify(Dictionary<string, object> req)
        {
            string devId = GetStr(req, "device_id", "");
            string charShort = GetStr(req, "char", "2A01");
            byte[] data = GetBytes(req, "data");
            if (data == null) data = new byte[0];

            GattLocalCharacteristic ch = (charShort == "2A03" && _char2A03 != null) ? _char2A03 : _char2A01;
            if (ch == null) throw new Exception("GATT server not started");

            var targets = new List<GattSubscribedClient>();
            if (!string.IsNullOrEmpty(devId))
            {
                GattSubscribedClient c;
                if (_subscribedClients.TryGetValue(devId, out c)) targets.Add(c);
            }
            if (targets.Count == 0)
            {
                foreach (var c in ch.SubscribedClients) targets.Add(c);
            }
            if (targets.Count == 0) throw new Exception("no subscribed GATT client");

            int totalChunks = 0;
            foreach (var client in targets)
            {
                int mtu = client.Session != null ? (int)client.Session.MaxPduSize : 23;
                int maxChunk = Math.Max(20, mtu - 3);
                int off = 0;
                do
                {
                    int len = Math.Min(maxChunk, data.Length - off);
                    byte[] chunk = new byte[len];
                    if (len > 0) System.Buffer.BlockCopy(data, off, chunk, 0, len);
                    var res = WaitOp(ch.NotifyValueAsync(ToBuf(chunk), client), 5000);
                    if (res != null && res.ProtocolError.HasValue)
                    {
                        throw new Exception("NotifyValueAsync protocol error: " + res.ProtocolError.Value);
                    }
                    totalChunks++;
                    off += len;
                } while (off < data.Length);
            }

            return new Dictionary<string, object>
            {
                { "chunks", totalChunks },
                { "bytes", data.Length }
            };
        }

        // ------------------------------------------------------------------ BLE Scanner

        private static int _scanGeneration;
        private static System.Threading.Timer _scanRetry;

        private static void ScanState(string status, string reason)
        {
            EmitEvent("scan_status", new Dictionary<string, object>
            {
                { "status", status }, { "error", reason }
            });
        }

        // Cancel pending recovery first. An old Stopped event must never
        // resurrect a watcher after an intentional stop or a LAN switch.
        private static void StopScanLocked()
        {
            ++_scanGeneration;
            if (_scanRetry != null) { _scanRetry.Dispose(); _scanRetry = null; }
            var old = _watcher;
            _watcher = null;
            if (old != null) { try { old.Stop(); } catch { } }
            _recentMatchedAddrs.Clear();
        }

        private static void RecoverScanLocked(int generation, bool active, int failures, string reason)
        {
            if (generation != _scanGeneration || _scanRetry != null) return;
            int delay = failures == 0 ? 1000 : failures == 1 ? 2500 : failures == 2 ? 5000 : 15000;
            ScanState("Retrying", reason);
            _scanRetry = new System.Threading.Timer(_ =>
            {
                lock (ScanLock)
                {
                    if (generation != _scanGeneration) return;
                    _scanRetry.Dispose();
                    _scanRetry = null;
                    StartScanLocked(generation, active, Math.Min(6, failures + 1));
                }
            }, null, delay, Timeout.Infinite);
        }

        private static bool StartScanLocked(int generation, bool active, int failures)
        {
            // Try extended active scanning, then normal active, then passive.
            // Periodically return to active mode when the adapter recovers.
            bool extended = failures == 0 || failures == 6;
            bool request = active && failures != 2 && failures != 3;
            var since = System.Diagnostics.Stopwatch.StartNew();
            try
            {
                var watcher = new BluetoothLEAdvertisementWatcher
                {
                    ScanningMode = request ? BluetoothLEScanningMode.Active : BluetoothLEScanningMode.Passive
                };
                _watcher = watcher;
                if (extended)
                {
                    try { watcher.AllowExtendedAdvertisements = true; } catch { extended = false; }
                }
                watcher.Received += OnBleAdvReceived;
                watcher.Stopped += (w, e) =>
                {
                    if (w != _watcher) return;
                    lock (ScanLock)
                    {
                        if (generation != _scanGeneration || w != _watcher) return;
                        _watcher = null;
                        int next = since.ElapsedMilliseconds > 30000 ? 0 : failures == 6 ? 3 : failures;
                        RecoverScanLocked(generation, active, next, e.Error.ToString());
                    }
                };
                watcher.Start();
                // WinRT returns from Start before the radio transitions out of
                // Created. Do not tear down a watcher which is still starting.
                for (int i = 0; i < 60 && watcher.Status == BluetoothLEAdvertisementWatcherStatus.Created; ++i)
                    Thread.Sleep(25);
                if (_watcher != watcher) return false;
                if (watcher.Status != BluetoothLEAdvertisementWatcherStatus.Started)
                    throw new InvalidOperationException(watcher.Status.ToString());
                ScanState(!request ? "Passive" : extended ? "ActiveExtended" : "Active", "Success");
                return true;
            }
            catch (Exception ex)
            {
                var old = _watcher;
                _watcher = null;
                if (old != null) { try { old.Stop(); } catch { } }
                RecoverScanLocked(generation, active, failures == 6 ? 3 : failures, ex.Message);
                return false;
            }
        }

        private static Dictionary<string, object> CmdScanStart(Dictionary<string, object> req)
        {
            lock (ScanLock)
            {
                StopScanLocked();
                _scanEmitAll = GetBool(req, "all", false);
                bool started = StartScanLocked(_scanGeneration, GetBool(req, "active", true), 0);
                return new Dictionary<string, object> { { "started", started } };
            }
        }

        private static Dictionary<string, object> CmdScanStop()
        {
            lock (ScanLock)
            {
                StopScanLocked();
                ScanState("Stopped", "Success");
            }
            return new Dictionary<string, object> { { "stopped", true } };
        }

        private static void OnBleAdvReceived(BluetoothLEAdvertisementWatcher sender, BluetoothLEAdvertisementReceivedEventArgs e)
        {
            try
            {
                if (sender != _watcher) return;
                bool match = _scanEmitAll;
                var mfgList = new List<Dictionary<string, object>>();
                foreach (var m in e.Advertisement.ManufacturerData)
                {
                    if (m.CompanyId == 0x027D || m.CompanyId == 0x09C6) match = true;
                    mfgList.Add(new Dictionary<string, object>
                    {
                        { "company", (int)m.CompanyId },
                        { "data", Convert.ToBase64String(FromBuf(m.Data)) }
                    });
                }

                var secList = new List<Dictionary<string, object>>();
                foreach (var s in e.Advertisement.DataSections)
                {
                    byte[] sb = FromBuf(s.Data);
                    if (s.DataType == 0x16 && sb.Length >= 2 && sb[0] == 0x35 && sb[1] == 0xFE)
                    {
                        match = true;
                    }
                    if (s.DataType == 0x16 || s.DataType == 0x09 || s.DataType == 0x08 || s.DataType == 0x03 || s.DataType == 0x02)
                    {
                        secList.Add(new Dictionary<string, object>
                        {
                            { "type", (int)s.DataType },
                            { "data", Convert.ToBase64String(sb) }
                        });
                    }
                }

                long nowMs = Environment.TickCount & 0x7FFFFFFF;
                if (match)
                {
                    if (_recentMatchedAddrs.Count >= 512) _recentMatchedAddrs.Clear();
                    _recentMatchedAddrs[e.BluetoothAddress] = nowMs;
                }
                else if (e.AdvertisementType == BluetoothLEAdvertisementType.ScanResponse)
                {
                    long prevMs;
                    if (_recentMatchedAddrs.TryGetValue(e.BluetoothAddress, out prevMs) && ((nowMs - prevMs) & 0x7FFFFFFF) < 15000)
                    {
                        match = true;
                    }
                }

                if (!match) return;

                string addrType = "unspecified";
                try { addrType = e.BluetoothAddressType.ToString().ToLowerInvariant(); } catch { }

                EmitEvent("ble_adv", new Dictionary<string, object>
                {
                    { "addr", FormatMac(e.BluetoothAddress, false) },
                    { "addr_type", addrType },
                    { "adv_type", e.AdvertisementType.ToString() },
                    { "rssi", (int)e.RawSignalStrengthInDBm },
                    { "local_name", e.Advertisement.LocalName ?? "" },
                    { "mfg", mfgList },
                    { "sections", secList }
                });
            }
            catch { }
        }

        // ------------------------------------------------------------------ BLE GATT Client

        private static Dictionary<string, object> CmdGattClientConnect(Dictionary<string, object> req)
        {
            string addrStr = GetStr(req, "addr", "");
            string addrTypeStr = GetStr(req, "addr_type", "random").ToLowerInvariant();
            int timeoutMs = GetInt(req, "timeout_ms", 15000);

            // Share the Go caller's timeout across address types and service queries.
            var clock = System.Diagnostics.Stopwatch.StartNew();
            Func<int> remaining = () => {
                int left = timeoutMs - (int)clock.ElapsedMilliseconds;
                if (left <= 0) throw new TimeoutException("GATT connect timeout: " + timeoutMs + "ms");
                return left;
            };
            ulong addr = ParseMac(addrStr);
            if (addr == 0) throw new Exception("invalid bluetooth addr: " + addrStr);

            BluetoothAddressType primaryType = BluetoothAddressType.Random;
            if (addrTypeStr == "public") primaryType = BluetoothAddressType.Public;
            else if (addrTypeStr == "unspecified") primaryType = BluetoothAddressType.Unspecified;

            BluetoothAddressType[] tryOrder = primaryType == BluetoothAddressType.Random
                ? new[] { BluetoothAddressType.Random, BluetoothAddressType.Public, BluetoothAddressType.Unspecified }
                : new[] { primaryType, BluetoothAddressType.Random, BluetoothAddressType.Public };

            BluetoothLEDevice dev = null;
            GattDeviceService targetSvc = null;
            GattCharacteristic writeChar = null;
            GattCharacteristic notifyChar = null;
            string lastErr = "";

            foreach (var at in tryOrder)
            {
                if (clock.ElapsedMilliseconds >= timeoutMs) break;
                try
                {
                    dev = WaitOp(BluetoothLEDevice.FromBluetoothAddressAsync(addr, at), remaining());
                    if (dev == null)
                    {
                        lastErr = "FromBluetoothAddressAsync(" + at + ") returned null";
                        continue;
                    }

                    // Phone may expose multiple 0xFE35 services (first empty, second has 2A00..2A03)!
                    var svcRes = WaitOp(dev.GetGattServicesForUuidAsync(ServiceUuidFe35, BluetoothCacheMode.Uncached), remaining());
                    if (svcRes == null || svcRes.Status != GattCommunicationStatus.Success || svcRes.Services.Count == 0)
                    {
                        // Fallback: enumerate all services and filter by UUID
                        svcRes = WaitOp(dev.GetGattServicesAsync(BluetoothCacheMode.Uncached), remaining());
                    }
                    if (svcRes == null || svcRes.Status != GattCommunicationStatus.Success)
                    {
                        lastErr = "GetGattServices(" + at + ") status=" + (svcRes != null ? svcRes.Status.ToString() : "null");
                        dev.Dispose();
                        dev = null;
                        continue;
                    }

                    foreach (var svc in svcRes.Services)
                    {
                        if (svc.Uuid != ServiceUuidFe35)
                        {
                            svc.Dispose();
                            continue;
                        }
                        var chRes = WaitOp(svc.GetCharacteristicsAsync(BluetoothCacheMode.Uncached), remaining());
                        if (chRes != null && chRes.Status == GattCommunicationStatus.Success && chRes.Characteristics.Count > 0)
                        {
                            GattCharacteristic w = null, n = null;
                            foreach (var ch in chRes.Characteristics)
                            {
                                if (ch.Uuid == CharUuid2A00) w = ch;
                                else if (ch.Uuid == CharUuid2A01) n = ch;
                            }
                            if (w != null && n != null)
                            {
                                targetSvc = svc;
                                writeChar = w;
                                notifyChar = n;
                                break;
                            }
                        }
                        svc.Dispose();
                    }

                    if (targetSvc != null) break;

                    lastErr = "FE35 service with 2A00/2A01 not found (" + at + ")";
                    dev.Dispose();
                    dev = null;
                }
                catch (Exception ex)
                {
                    lastErr = at + ": " + ex.Message;
                    if (dev != null) { try { dev.Dispose(); } catch { } dev = null; }
                }
            }

            if (dev == null || targetSvc == null || writeChar == null || notifyChar == null)
            {
                throw new Exception("GATT connect failed: " + lastErr);
            }

            string connId = "gc" + Interlocked.Increment(ref _nextConnId);
            var conn = new GattClientConn
            {
                ConnId = connId,
                Address = addr,
                Device = dev,
                Service = targetSvc,
                WriteChar = writeChar,
                NotifyChar = notifyChar,
                Mtu = 23
            };

            try
            {
                var session = WaitOp(GattSession.FromDeviceIdAsync(dev.BluetoothDeviceId), Math.Min(5000, remaining()));
                if (session != null)
                {
                    conn.Session = session;
                    try { session.MaintainConnection = true; } catch { }
                    conn.Mtu = Math.Max(23, (int)session.MaxPduSize);
                    session.MaxPduSizeChanged += (s, obj) =>
                    {
                        conn.Mtu = Math.Max(23, (int)s.MaxPduSize);
                    };
                }
            }
            catch { }

            notifyChar.ValueChanged += (ch, args) =>
            {
                try
                {
                    byte[] bytes = FromBuf(args.CharacteristicValue);
                    EmitEvent("gatt_client_notify", new Dictionary<string, object>
                    {
                        { "conn_id", connId },
                        { "data", Convert.ToBase64String(bytes) }
                    });
                }
                catch { }
            };

            try
            {
                var subStatus = WaitOp(notifyChar.WriteClientCharacteristicConfigurationDescriptorAsync(GattClientCharacteristicConfigurationDescriptorValue.Notify), remaining());
                if (subStatus != GattCommunicationStatus.Success)
                    throw new Exception("Subscribe 2A01 failed: " + subStatus);
            }
            catch
            {
                conn.Close();
                throw;
            }

            dev.ConnectionStatusChanged += (d, obj) =>
            {
                if (d.ConnectionStatus == BluetoothConnectionStatus.Disconnected)
                {
                    EmitEvent("gatt_client_disconnect", new Dictionary<string, object>
                    {
                        { "conn_id", connId },
                        { "addr", FormatMac(addr, false) }
                    });
                }
            };

            _gattClients[connId] = conn;

            return new Dictionary<string, object>
            {
                { "conn_id", connId },
                { "mtu", conn.Mtu },
                { "addr", FormatMac(addr, false) }
            };
        }

        private static Dictionary<string, object> CmdGattClientWrite(Dictionary<string, object> req)
        {
            string connId = GetStr(req, "conn_id", "");
            byte[] data = GetBytes(req, "data");
            if (data == null) data = new byte[0];

            GattClientConn conn;
            if (!_gattClients.TryGetValue(connId, out conn) || conn.WriteChar == null)
            {
                throw new Exception("unknown gatt client conn_id: " + connId);
            }

            GattWriteOption opt = GattWriteOption.WriteWithResponse;
            if (!conn.WriteChar.CharacteristicProperties.HasFlag(GattCharacteristicProperties.Write) &&
                conn.WriteChar.CharacteristicProperties.HasFlag(GattCharacteristicProperties.WriteWithoutResponse))
            {
                opt = GattWriteOption.WriteWithoutResponse;
            }

            int chunks = 0;
            lock (conn.WriteLock)
            {
                int mtu = conn.Session != null ? Math.Max(conn.Mtu, (int)conn.Session.MaxPduSize) : conn.Mtu;
                int maxChunk = Math.Max(20, mtu - 3);
                int off = 0;
                do
                {
                    int len = Math.Min(maxChunk, data.Length - off);
                    byte[] chunk = new byte[len];
                    if (len > 0) System.Buffer.BlockCopy(data, off, chunk, 0, len);
                    var res = WaitOp(conn.WriteChar.WriteValueWithResultAsync(ToBuf(chunk), opt), 10000);
                    if (res == null || res.Status != GattCommunicationStatus.Success)
                    {
                        throw new Exception("GATT write failed: " + (res != null ? res.Status.ToString() : "null"));
                    }
                    chunks++;
                    off += len;
                } while (off < data.Length);
            }

            return new Dictionary<string, object>
            {
                { "chunks", chunks },
                { "bytes", data.Length }
            };
        }

        private static Dictionary<string, object> CmdGattClientDisconnect(Dictionary<string, object> req)
        {
            string connId = GetStr(req, "conn_id", "");
            GattClientConn conn;
            if (_gattClients.TryRemove(connId, out conn))
            {
                conn.Close();
            }
            return new Dictionary<string, object> { { "disconnected", true } };
        }

        // ------------------------------------------------------------------ Wi-Fi Direct Legacy AP GO

        private static Dictionary<string, object> CmdP2pStart(Dictionary<string, object> req)
        {
            string ssid = GetStr(req, "ssid", "");
            string pass = GetStr(req, "passphrase", "");
            if (string.IsNullOrEmpty(ssid))
            {
                string rnd = Guid.NewGuid().ToString("N").Substring(0, 2);
                ssid = "DIRECT-" + rnd + "-HonShare";
            }
            if (string.IsNullOrEmpty(pass) || pass.Length < 8)
            {
                pass = Guid.NewGuid().ToString("N").Substring(0, 8);
            }

            string finalStatus = "";
            lock (P2pLock)
            {
                StopP2pLocked();

                _p2pListener = new WiFiDirectConnectionListener();
                _p2pListener.ConnectionRequested += (sender, args) =>
                {
                    try
                    {
                        var connReq = args.GetConnectionRequest();
                        EmitEvent("p2p_connection_requested", new Dictionary<string, object>
                        {
                            { "device_id", connReq.DeviceInformation.Id },
                            { "name", connReq.DeviceInformation.Name }
                        });
                        var dev = WaitOp(WiFiDirectDevice.FromIdAsync(connReq.DeviceInformation.Id), 5000);
                        if (dev != null)
                        {
                            lock (P2pLock) { _p2pDevices.Add(dev); }
                        }
                    }
                    catch { }
                };

                _p2pPub = new WiFiDirectAdvertisementPublisher();
                _p2pPub.Advertisement.IsAutonomousGroupOwnerEnabled = true;
                _p2pPub.Advertisement.ListenStateDiscoverability = WiFiDirectAdvertisementListenStateDiscoverability.Normal;
                _p2pPub.Advertisement.LegacySettings.IsEnabled = true;
                _p2pPub.Advertisement.LegacySettings.Ssid = ssid;
                _p2pPub.Advertisement.LegacySettings.Passphrase = new PasswordCredential { Password = pass };

                var ev = new ManualResetEventSlim(false);
                _p2pPub.StatusChanged += (s, e) =>
                {
                    finalStatus = e.Status + "(" + e.Error + ")";
                    if (e.Status == WiFiDirectAdvertisementPublisherStatus.Started ||
                        e.Status == WiFiDirectAdvertisementPublisherStatus.Aborted)
                    {
                        ev.Set();
                    }
                    EmitEvent("p2p_status", new Dictionary<string, object>
                    {
                        { "status", e.Status.ToString() },
                        { "error", e.Error.ToString() }
                    });
                };

                _p2pPub.Start();
                ev.Wait(5000);

                if (_p2pPub.Status != WiFiDirectAdvertisementPublisherStatus.Started)
                {
                    throw new Exception("WiFiDirectAdvertisementPublisher failed to start: " + finalStatus);
                }

                // Read back effective SSID/Passphrase assigned by OS
                ssid = _p2pPub.Advertisement.LegacySettings.Ssid;
                pass = _p2pPub.Advertisement.LegacySettings.Passphrase.Password;
            }

            // Wait up to 2.5s for Windows to bring up the Wi-Fi Direct Virtual Adapter with IPv4 (usually 192.168.137.1)
            string p2pMac = "", goIp = "";
            for (int i = 0; i < 25; i++)
            {
                FindP2pAdapter(out p2pMac, out goIp);
                if (!string.IsNullOrEmpty(goIp) && !string.IsNullOrEmpty(p2pMac)) break;
                Thread.Sleep(100);
            }
            if (string.IsNullOrEmpty(goIp)) goIp = "192.168.137.1";

            int ch, freq;
            WlanNative.GetCurrentChannelAndFreq(out ch, out freq);
            if (freq == 0)
            {
                ch = 6;
                freq = 2437;
            }

            return new Dictionary<string, object>
            {
                { "ssid", ssid },
                { "passphrase", pass },
                { "go_ip", goIp },
                { "p2p_mac", p2pMac },
                { "channel", ch },
                { "freq", freq },
                { "status", finalStatus }
            };
        }

        private static Dictionary<string, object> CmdP2pStop()
        {
            lock (P2pLock)
            {
                StopP2pLocked();
            }
            return new Dictionary<string, object> { { "stopped", true } };
        }

        private static void StopP2pLocked()
        {
            foreach (var d in _p2pDevices)
            {
                try { d.Dispose(); } catch { }
            }
            _p2pDevices.Clear();
            if (_p2pPub != null)
            {
                try { _p2pPub.Stop(); } catch { }
                _p2pPub = null;
            }
            _p2pListener = null;
        }

        private static void FindP2pAdapter(out string p2pMac, out string goIp)
        {
            p2pMac = "";
            goIp = "";
            string fallbackMac = "";
            string fallbackIp = "";
            try
            {
                foreach (var ni in NetworkInterface.GetAllNetworkInterfaces())
                {
                    string desc = ni.Description ?? "";
                    string name = ni.Name ?? "";
                    bool isWfd = desc.IndexOf("Wi-Fi Direct", StringComparison.OrdinalIgnoreCase) >= 0 ||
                                 name.IndexOf("Local Area Connection*", StringComparison.OrdinalIgnoreCase) >= 0 ||
                                 name.IndexOf("本地连接*", StringComparison.OrdinalIgnoreCase) >= 0;
                    if (!isWfd) continue;

                    string mac = FormatNicMac(ni.GetPhysicalAddress());
                    if (!string.IsNullOrEmpty(mac) && string.IsNullOrEmpty(fallbackMac))
                    {
                        fallbackMac = mac;
                    }

                    var props = ni.GetIPProperties();
                    foreach (var ua in props.UnicastAddresses)
                    {
                        if (ua.Address.AddressFamily != AddressFamily.InterNetwork) continue;
                        string ip = ua.Address.ToString();
                        if (ip.StartsWith("192.168.137.") || ip.StartsWith("192.168.49."))
                        {
                            if (ni.OperationalStatus == OperationalStatus.Up)
                            {
                                goIp = ip;
                                p2pMac = mac;
                                return;
                            }
                            if (string.IsNullOrEmpty(fallbackIp))
                            {
                                fallbackIp = ip;
                                if (!string.IsNullOrEmpty(mac)) fallbackMac = mac;
                            }
                        }
                        else if (ni.OperationalStatus == OperationalStatus.Up && !ip.StartsWith("169.254.") && string.IsNullOrEmpty(goIp))
                        {
                            goIp = ip;
                            p2pMac = mac;
                        }
                    }
                }
            }
            catch { }
            if (string.IsNullOrEmpty(goIp)) goIp = fallbackIp;
            if (string.IsNullOrEmpty(p2pMac)) p2pMac = fallbackMac;
        }

        // ------------------------------------------------------------------ Helpers

        private static void CleanupAll()
        {
            try
            {
                lock (ScanLock)
                {
                    StopScanLocked();
                }
            }
            catch { }
            try
            {
                lock (AdvLock)
                {
                    StopAdvertisingLocked(false);
                    _gattProvider = null;
                }
            }
            catch { }
            foreach (var kv in _gattClients.ToArray())
            {
                kv.Value.Close();
            }
            _gattClients.Clear();
            try
            {
                lock (P2pLock) { StopP2pLocked(); }
            }
            catch { }
        }

        private static IBuffer ToBuf(byte[] data)
        {
            var w = new DataWriter();
            if (data != null && data.Length > 0) w.WriteBytes(data);
            return w.DetachBuffer();
        }

        private static byte[] FromBuf(IBuffer buf)
        {
            if (buf == null || buf.Length == 0) return new byte[0];
            var r = DataReader.FromBuffer(buf);
            byte[] b = new byte[buf.Length];
            r.ReadBytes(b);
            return b;
        }

        private static T WaitOp<T>(IAsyncOperation<T> op, int timeoutMs)
        {
            var ev = new ManualResetEventSlim(false);
            op.Completed = (info, status) => ev.Set();
            if (!ev.Wait(timeoutMs))
            {
                try { op.Cancel(); } catch { }
                throw new TimeoutException("WinRT async op timed out after " + timeoutMs + "ms");
            }
            if (op.Status == AsyncStatus.Error)
            {
                throw op.ErrorCode ?? new Exception("WinRT async op failed");
            }
            return op.GetResults();
        }

        private static string FormatMac(ulong addr, bool upperWithColons)
        {
            if (addr == 0) return "";
            byte[] b = new byte[6];
            for (int i = 0; i < 6; i++) b[5 - i] = (byte)((addr >> (i * 8)) & 0xFF);
            if (upperWithColons) return string.Join(":", b.Select(x => x.ToString("X2")));
            return string.Join(":", b.Select(x => x.ToString("X2")));
        }

        private static string FormatNicMac(PhysicalAddress pa)
        {
            if (pa == null) return "";
            byte[] b = pa.GetAddressBytes();
            if (b == null || b.Length != 6) return "";
            return string.Join(":", b.Select(x => x.ToString("x2")));
        }

        private static ulong ParseMac(string s)
        {
            if (string.IsNullOrEmpty(s)) return 0;
            string hex = s.Replace(":", "").Replace("-", "").Trim();
            if (hex.Length != 12) return 0;
            return Convert.ToUInt64(hex, 16);
        }

        private static string GetStr(Dictionary<string, object> d, string key, string def)
        {
            object v;
            if (d != null && d.TryGetValue(key, out v) && v != null) return v.ToString();
            return def;
        }

        private static int GetInt(Dictionary<string, object> d, string key, int def)
        {
            object v;
            if (d != null && d.TryGetValue(key, out v) && v != null)
            {
                int i;
                if (int.TryParse(v.ToString(), out i)) return i;
            }
            return def;
        }

        private static bool GetBool(Dictionary<string, object> d, string key, bool def)
        {
            object v;
            if (d != null && d.TryGetValue(key, out v) && v != null)
            {
                if (v is bool) return (bool)v;
                bool b;
                if (bool.TryParse(v.ToString(), out b)) return b;
            }
            return def;
        }

        private static byte[] GetBytes(Dictionary<string, object> d, string key)
        {
            string s = GetStr(d, key, "");
            if (string.IsNullOrEmpty(s)) return null;
            return Convert.FromBase64String(s);
        }

        private static void EmitResp(string id, bool ok, object data, string error)
        {
            var obj = new Dictionary<string, object>
            {
                { "type", "resp" },
                { "id", id },
                { "ok", ok }
            };
            if (data != null) obj["data"] = data;
            if (!string.IsNullOrEmpty(error)) obj["error"] = error;
            WriteJsonLine(obj);
        }

        private static void EmitEvent(string name, object data)
        {
            var obj = new Dictionary<string, object>
            {
                { "type", "event" },
                { "event", name },
                { "data", data }
            };
            WriteJsonLine(obj);
        }

        private static void WriteJsonLine(object obj)
        {
            lock (StdoutLock)
            {
                string line = Json.Serialize(obj);
                Console.Out.WriteLine(line);
                Console.Out.Flush();
            }
        }
    }
}
