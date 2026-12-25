using System;
using System.Collections.Concurrent;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Net;
using System.Net.NetworkInformation;
using System.Net.Sockets;
using System.Runtime.InteropServices;
using System.Security;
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
using Windows.Networking.Connectivity;
using Windows.Networking.NetworkOperators;
using Windows.Security.Credentials;
using Windows.Storage.Streams;

namespace HonShareWinRT
{
    internal static class WlanNative
    {
        private const uint WlanIntfOpcodeCurrentConnection = 7;
        private const uint WlanIntfOpcodeChannelNumber = 8;

        [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
        private struct WLAN_INTERFACE_INFO
        {
            public Guid InterfaceGuid;
            [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 256)]
            public string strInterfaceDescription;
            public uint isState; // 1 = wlan_interface_state_connected
        }

        [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
        private struct WLAN_CONNECTION_PARAMETERS
        {
            public uint wlanConnectionMode; // 0 = wlan_connection_mode_profile
            [MarshalAs(UnmanagedType.LPWStr)]
            public string strProfile;
            public IntPtr pDot11Ssid;
            public IntPtr pDesiredBssidList;
            public uint dot11BssType; // 1 = dot11_BSS_type_infrastructure
            public uint dwFlags;
        }

        [DllImport("wlanapi.dll")]
        private static extern uint WlanOpenHandle(uint dwClientVersion, IntPtr pReserved, out uint pdwNegotiatedVersion, out IntPtr phClientHandle);

        [DllImport("wlanapi.dll")]
        private static extern uint WlanCloseHandle(IntPtr hClientHandle, IntPtr pReserved);

        [DllImport("wlanapi.dll")]
        private static extern uint WlanEnumInterfaces(IntPtr hClientHandle, IntPtr pReserved, out IntPtr ppInterfaceList);

        [DllImport("wlanapi.dll")]
        private static extern uint WlanQueryInterface(IntPtr hClientHandle, ref Guid pInterfaceGuid, uint OpCode, IntPtr pReserved, out uint pdwDataSize, out IntPtr ppData, IntPtr pWlanOpcodeValueType);

        [DllImport("wlanapi.dll", CharSet = CharSet.Unicode)]
        private static extern uint WlanSetProfile(IntPtr hClientHandle, ref Guid pInterfaceGuid, uint dwFlags, string strProfileXml, string strAllUserProfileSecurity, bool bOverwrite, IntPtr pReserved, out uint pdwReasonCode);

        [DllImport("wlanapi.dll", CharSet = CharSet.Unicode)]
        private static extern uint WlanConnect(IntPtr hClientHandle, ref Guid pInterfaceGuid, ref WLAN_CONNECTION_PARAMETERS pConnectionParameters, IntPtr pReserved);

        [DllImport("wlanapi.dll")]
        private static extern uint WlanDisconnect(IntPtr hClientHandle, ref Guid pInterfaceGuid, IntPtr pReserved);

        [DllImport("wlanapi.dll", CharSet = CharSet.Unicode)]
        private static extern uint WlanDeleteProfile(IntPtr hClientHandle, ref Guid pInterfaceGuid, string strProfileName, IntPtr pReserved);

        [DllImport("wlanapi.dll")]
        private static extern void WlanFreeMemory(IntPtr pMemory);

        public static void ConnectGcProfile(string ssid, string passphrase, int timeoutMs, out Guid ifaceGuid, out string profileName, out string previous, out string localIp)
        {
            ifaceGuid = Guid.Empty;
            profileName = "";
            previous = "";
            bool installed = false;
            localIp = "";
            if (string.IsNullOrEmpty(ssid) || string.IsNullOrEmpty(passphrase))
                throw new ArgumentException("ssid and passphrase are required for GC connect");
            if (timeoutMs <= 0) timeoutMs = 15000;

            IntPtr handle = IntPtr.Zero;
            IntPtr listPtr = IntPtr.Zero;
            try
            {
                uint ver;
                uint rc = WlanOpenHandle(2, IntPtr.Zero, out ver, out handle);
                if (rc != 0) throw new Exception("WlanOpenHandle failed: " + rc);
                rc = WlanEnumInterfaces(handle, IntPtr.Zero, out listPtr);
                if (rc != 0 || listPtr == IntPtr.Zero) throw new Exception("WlanEnumInterfaces failed: " + rc);

                int count = Marshal.ReadInt32(listPtr, 0);
                if (count <= 0) throw new Exception("no WLAN interface available");

                int infoSize = Marshal.SizeOf(typeof(WLAN_INTERFACE_INFO));
                IntPtr cur = IntPtr.Add(listPtr, 8);
                Guid firstGuid = Guid.Empty;
                for (int i = 0; i < count; i++)
                {
                    var info = (WLAN_INTERFACE_INFO)Marshal.PtrToStructure(cur, typeof(WLAN_INTERFACE_INFO));
                    cur = IntPtr.Add(cur, infoSize);
                    if (firstGuid == Guid.Empty) firstGuid = info.InterfaceGuid;
                    string desc = info.strInterfaceDescription ?? "";
                    if (desc.IndexOf("Wi-Fi Direct", StringComparison.OrdinalIgnoreCase) < 0)
                    {
                        ifaceGuid = info.InterfaceGuid;
                        if (info.isState == 1) break;
                    }
                }
                if (ifaceGuid == Guid.Empty) ifaceGuid = firstGuid;

                previous = CurrentProfile(handle, ifaceGuid);
                if (previous == null) throw new Exception("Cannot read current WLAN profile");
                profileName = "HShareGC-" + Guid.NewGuid().ToString("N").Substring(0, 8);
                string escName = SecurityElement.Escape(profileName);
                string escSsid = SecurityElement.Escape(ssid);
                string escPass = SecurityElement.Escape(passphrase);
                string xml = "<?xml version=\"1.0\"?>"
                    + "<WLANProfile xmlns=\"http://www.microsoft.com/networking/WLAN/profile/v1\">"
                    + "<name>" + escName + "</name>"
                    + "<SSIDConfig><SSID><name>" + escSsid + "</name></SSID><nonBroadcast>true</nonBroadcast></SSIDConfig>"
                    + "<connectionType>ESS</connectionType>"
                    + "<connectionMode>manual</connectionMode>"
                    + "<MSM><security><authEncryption>"
                    + "<authentication>WPA2PSK</authentication>"
                    + "<encryption>AES</encryption>"
                    + "<useOneX>false</useOneX>"
                    + "</authEncryption><sharedKey>"
                    + "<keyType>passPhrase</keyType>"
                    + "<protected>false</protected>"
                    + "<keyMaterial>" + escPass + "</keyMaterial>"
                    + "</sharedKey></security></MSM>"
                    + "</WLANProfile>";

                uint reasonCode;
                rc = WlanSetProfile(handle, ref ifaceGuid, 2, xml, null, false, IntPtr.Zero, out reasonCode);
                if (rc != 0)
                {
                    throw new Exception(string.Format("WlanSetProfile failed: rc={0} reason={1}", rc, reasonCode));
                }

                installed = true;
                rc = ConnectProfile(handle, ifaceGuid, profileName);
                if (rc != 0) throw new Exception("WlanConnect failed: rc=" + rc);

                DateTime deadline = DateTime.UtcNow.AddMilliseconds(timeoutMs);
                string guidStr = ifaceGuid.ToString("B").ToUpperInvariant();
                bool assocOk = false;
                while (DateTime.UtcNow < deadline)
                {
                    assocOk = CurrentProfile(handle, ifaceGuid) == profileName;
                    if (assocOk)
                    {
                        foreach (var ni in NetworkInterface.GetAllNetworkInterfaces())
                        {
                            if (ni.OperationalStatus != OperationalStatus.Up) continue;
                            if (string.IsNullOrEmpty(ni.Id) || ni.Id.ToUpperInvariant().IndexOf(guidStr, StringComparison.Ordinal) < 0) continue;
                            foreach (var ua in ni.GetIPProperties().UnicastAddresses)
                            {
                                if (ua.Address.AddressFamily != AddressFamily.InterNetwork) continue;
                                string ip = ua.Address.ToString();
                                if (!ip.StartsWith("169.254.") && ip != "0.0.0.0")
                                {
                                    localIp = ip;
                                    return;
                                }
                            }
                        }
                    }
                    Thread.Sleep(200);
                }

                throw new Exception(assocOk ? "WLAN GC connected but DHCP IPv4 timed out" : "WLAN GC association timed out for SSID " + ssid);
            }
            finally
            {
                if (installed && localIp.Length == 0) ReleaseProfile(handle, ifaceGuid, profileName, previous);
                if (listPtr != IntPtr.Zero) WlanFreeMemory(listPtr);
                if (handle != IntPtr.Zero) WlanCloseHandle(handle, IntPtr.Zero);
            }
        }

        private static string CurrentProfile(IntPtr handle, Guid iface)
        {
            uint size;
            IntPtr data = IntPtr.Zero;
            try
            {
                uint rc = WlanQueryInterface(handle, ref iface, WlanIntfOpcodeCurrentConnection, IntPtr.Zero, out size, out data, IntPtr.Zero);
                if (rc == 5023) return ""; // ERROR_INVALID_STATE, disconnected
                if (rc != 0 || data == IntPtr.Zero || size < 520) return null;
                if (Marshal.ReadInt32(data) != 1) return "";
                return Marshal.PtrToStringUni(IntPtr.Add(data, 8), 256).Split('\0')[0];
            }
            finally { if (data != IntPtr.Zero) WlanFreeMemory(data); }
        }

        private static uint ConnectProfile(IntPtr handle, Guid iface, string name)
        {
            var cp = new WLAN_CONNECTION_PARAMETERS { wlanConnectionMode = 0, strProfile = name, dot11BssType = 1 };
            return WlanConnect(handle, ref iface, ref cp, IntPtr.Zero);
        }

        private static void ReleaseProfile(IntPtr handle, Guid iface, string name, string previous)
        {
            // A manual network change takes priority over restoring the old connection.
            string current = CurrentProfile(handle, iface);
            if (current == name) WlanDisconnect(handle, ref iface, IntPtr.Zero);
            WlanDeleteProfile(handle, ref iface, name, IntPtr.Zero);
            if ((current == name || current == "") && !string.IsNullOrEmpty(previous))
                ConnectProfile(handle, iface, previous);
        }

        public static void DisconnectGcProfile(Guid ifaceGuid, string profileName, string previous)
        {
            if (ifaceGuid == Guid.Empty || string.IsNullOrEmpty(profileName)) return;
            IntPtr handle = IntPtr.Zero;
            try
            {
                uint ver;
                if (WlanOpenHandle(2, IntPtr.Zero, out ver, out handle) != 0) return;
                ReleaseProfile(handle, ifaceGuid, profileName, previous);
            }
            catch { }
            finally
            {
                if (handle != IntPtr.Zero) WlanCloseHandle(handle, IntPtr.Zero);
            }
        }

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

    // Decoupled ("枪弹分离") external driver/helper DLL locator.
    // Searches user-configured driver directories first, then optional OEM system paths,
    // without requiring HShare to bundle copyrighted vendor DLLs.
    internal static class DriverLocator
    {
        public static string Locate(string dllName, string explicitPath, string driversDir, params string[] systemCandidates)
        {
            var candidates = new List<string>();
            if (!string.IsNullOrEmpty(explicitPath))
            {
                if (Directory.Exists(explicitPath))
                    candidates.Add(Path.Combine(explicitPath, dllName));
                else
                    candidates.Add(explicitPath);
            }
            if (!string.IsNullOrEmpty(driversDir))
            {
                candidates.Add(Path.Combine(driversDir, dllName));
            }
            string envDir = Environment.GetEnvironmentVariable("HSHARE_DRIVERS_DIR");
            if (!string.IsNullOrEmpty(envDir))
            {
                candidates.Add(Path.Combine(envDir, dllName));
            }
            try
            {
                string baseDir = AppDomain.CurrentDomain.BaseDirectory;
                if (!string.IsNullOrEmpty(baseDir))
                    candidates.Add(Path.Combine(baseDir, "drivers", dllName));
            }
            catch { }
            try
            {
                string localApp = Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData);
                if (!string.IsNullOrEmpty(localApp))
                    candidates.Add(Path.Combine(localApp, "HShare", "drivers", dllName));
            }
            catch { }
            if (systemCandidates != null)
            {
                foreach (var sc in systemCandidates)
                {
                    if (!string.IsNullOrEmpty(sc)) candidates.Add(sc);
                }
            }
            foreach (var p in candidates)
            {
                try
                {
                    if (!string.IsNullOrEmpty(p) && File.Exists(p)) return Path.GetFullPath(p);
                }
                catch { }
            }
            return "";
        }
    }

    // Pure Win32 DeviceIoControl client for Realtek Bluetooth \\.\BtFilter multi-adv
    // driver interface (IOCTL formula (cmd | 0x88D00) << 2). Zero vendor DLL dependency.
    internal sealed class RealtekIoctlAdv
    {
        private const string DevicePath = @"\\.\BtFilter";
        private const uint GENERIC_READ = 0x80000000u;
        private const uint GENERIC_WRITE = 0x40000000u;
        private const uint OPEN_EXISTING = 3u;
        private const uint FILE_ATTRIBUTE_NORMAL = 0x80u;
        private const int ERROR_IO_PENDING = 997;

        private const uint IoctlSetMultiAdvParam = (0x2Bu | 0x88D00u) << 2; // 0x2234AC
        private const uint IoctlSetAdvData = (0x2Cu | 0x88D00u) << 2;       // 0x2234B0
        private const uint IoctlEnableAdv = (0x2Du | 0x88D00u) << 2;        // 0x2234B4
        private const uint IoctlCloseAdv = (0x2Eu | 0x88D00u) << 2;         // 0x2234B8
        private const uint IoctlSetScanRspData = (0x34u | 0x88D00u) << 2;   // 0x2234D0

        private static readonly IntPtr INVALID_HANDLE_VALUE = new IntPtr(-1);

        [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
        private static extern IntPtr CreateFileW(
            string lpFileName, uint dwDesiredAccess, uint dwShareMode, IntPtr lpSecurityAttributes,
            uint dwCreationDisposition, uint dwFlagsAndAttributes, IntPtr hTemplateFile);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool DeviceIoControl(
            IntPtr hDevice, uint dwIoControlCode,
            byte[] lpInBuffer, uint nInBufferSize,
            byte[] lpOutBuffer, uint nOutBufferSize,
            out uint lpBytesReturned, IntPtr lpOverlapped);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool CloseHandle(IntPtr hObject);

        private IntPtr _handle = INVALID_HANDLE_VALUE;
        private readonly List<byte> _activeInstances = new List<byte>();

        public bool IsActive { get { return _handle != INVALID_HANDLE_VALUE && _activeInstances.Count > 0; } }

        public static bool Probe()
        {
            IntPtr h = CreateFileW(DevicePath, GENERIC_READ | GENERIC_WRITE, 0, IntPtr.Zero, OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL, IntPtr.Zero);
            if (h == INVALID_HANDLE_VALUE || h == IntPtr.Zero) return false;
            CloseHandle(h);
            return true;
        }

        private bool SendIoctl(uint code, byte[] input, out int win32Err, out uint drvStatus)
        {
            win32Err = 0;
            drvStatus = 0;
            byte[] outBuf = new byte[4];
            uint ret;
            bool ok = DeviceIoControl(_handle, code, input, (uint)input.Length, outBuf, 4, out ret, IntPtr.Zero);
            if (!ok)
            {
                win32Err = Marshal.GetLastWin32Error();
                if (win32Err == ERROR_IO_PENDING) return true;
                return false;
            }
            if (ret >= 4) drvStatus = BitConverter.ToUInt32(outBuf, 0);
            return drvStatus == 0;
        }

        public Dictionary<string, object> StartSlots(List<RawAdvSlot> slots, ushort intervalUnits)
        {
            StopAll();
            if (slots == null || slots.Count == 0) throw new ArgumentException("realtek-ioctl: no slots provided");
            if (intervalUnits < 0x20) intervalUnits = 0x50;

            _handle = CreateFileW(DevicePath, GENERIC_READ | GENERIC_WRITE, 0, IntPtr.Zero, OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL, IntPtr.Zero);
            if (_handle == INVALID_HANDLE_VALUE || _handle == IntPtr.Zero)
            {
                _handle = INVALID_HANDLE_VALUE;
                throw new Exception(@"realtek-ioctl: CreateFileW(\\.\BtFilter) failed: win32=" + Marshal.GetLastWin32Error());
            }

            var started = new List<string>();
            int count = Math.Min(slots.Count, 4);
            for (int i = 0; i < count; i++)
            {
                byte inst = (byte)(i + 1);
                var s = slots[i];
                byte[] adv = s.AdvData ?? new byte[0];
                byte[] sr = s.ScanRspData ?? new byte[0];
                if (adv.Length > 31) throw new ArgumentException("realtek-ioctl: ADV_IND > 31B");
                if (sr.Length > 31) throw new ArgumentException("realtek-ioctl: SCAN_RSP > 31B");

                byte[] param = new byte[23];
                param[0] = (byte)(intervalUnits & 0xFF);
                param[1] = (byte)((intervalUnits >> 8) & 0xFF);
                param[2] = (byte)(intervalUnits & 0xFF);
                param[3] = (byte)((intervalUnits >> 8) & 0xFF);
                param[4] = 0x00; // ADV_IND connectable & scannable
                if (s.RandomMac != null && s.RandomMac.Length == 6)
                {
                    param[5] = 0x01; // random address
                    System.Buffer.BlockCopy(s.RandomMac, 0, param, 6, 6);
                }
                else
                {
                    param[5] = 0x00; // public BT MAC
                }
                param[19] = 0x07; // ch 37/38/39
                param[20] = 0x00; // filter policy
                param[21] = inst; // instance 1..4
                param[22] = 0x00; // tx power

                int err;
                uint st;
                if (!SendIoctl(IoctlSetMultiAdvParam, param, out err, out st))
                {
                    StopAll();
                    throw new Exception(string.Format("realtek-ioctl: SetMultiAdvParam(inst={0}) failed: win32={1} status={2}", inst, err, st));
                }

                byte[] advBuf = new byte[1 + adv.Length];
                advBuf[0] = inst;
                if (adv.Length > 0) System.Buffer.BlockCopy(adv, 0, advBuf, 1, adv.Length);
                if (!SendIoctl(IoctlSetAdvData, advBuf, out err, out st))
                {
                    StopAll();
                    throw new Exception(string.Format("realtek-ioctl: SetAdvData(inst={0}) failed: win32={1} status={2}", inst, err, st));
                }

                if (sr.Length > 0)
                {
                    byte[] srBuf = new byte[1 + sr.Length];
                    srBuf[0] = inst;
                    System.Buffer.BlockCopy(sr, 0, srBuf, 1, sr.Length);
                    if (!SendIoctl(IoctlSetScanRspData, srBuf, out err, out st))
                    {
                        StopAll();
                        throw new Exception(string.Format("realtek-ioctl: SetScanRspData(inst={0}) failed: win32={1} status={2}", inst, err, st));
                    }
                }

                if (!SendIoctl(IoctlEnableAdv, new byte[] { inst }, out err, out st))
                {
                    StopAll();
                    throw new Exception(string.Format("realtek-ioctl: EnableAdv(inst={0}) failed: win32={1} status={2}", inst, err, st));
                }

                _activeInstances.Add(inst);
                started.Add(string.Format("inst{0}(adv={1}B,sr={2}B)", inst, adv.Length, sr.Length));
            }
            return new Dictionary<string, object>
            {
                { "realtek_ioctl_device", DevicePath },
                { "realtek_slots", started }
            };
        }

        public bool Rearm()
        {
            if (_handle == INVALID_HANDLE_VALUE || _activeInstances.Count == 0) return false;
            bool ok = true;
            foreach (byte inst in _activeInstances)
            {
                int err;
                uint st;
                if (!SendIoctl(IoctlEnableAdv, new byte[] { inst }, out err, out st)) ok = false;
            }
            return ok;
        }

        public void StopAll()
        {
            if (_handle != INVALID_HANDLE_VALUE && _handle != IntPtr.Zero)
            {
                foreach (byte inst in _activeInstances)
                {
                    int err;
                    uint st;
                    try { SendIoctl(IoctlCloseAdv, new byte[] { inst }, out err, out st); } catch { }
                }
                _activeInstances.Clear();
                CloseHandle(_handle);
                _handle = INVALID_HANDLE_VALUE;
            }
            else
            {
                _activeInstances.Clear();
            }
        }
    }

    // Pure Win32 Windows BT Radio IOCTL_BTH_HCI_VENDOR_COMMAND (0x410050) client
    // for Qualcomm/Atheros multi-adv (opcode 0xFD54). Zero vendor DLL dependency.
    internal sealed class QualcommHciAdv
    {
        private const uint IOCTL_BTH_HCI_VENDOR_COMMAND = 0x410050u;
        private const ushort OpcodeMultiAdv = 0xFD54;
        private const ushort MfgQualcomm = 0x001D;
        private const ushort MfgAtheros = 0x0045;

        [StructLayout(LayoutKind.Sequential)]
        private struct BLUETOOTH_FIND_RADIO_PARAMS
        {
            public uint dwSize;
        }

        [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
        private struct BLUETOOTH_RADIO_INFO
        {
            public uint dwSize;
            public ulong address;
            [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 248)]
            public string szName;
            public uint ulClassofDevice;
            public ushort lmpSubversion;
            public ushort manufacturer;
        }

        [DllImport("BluetoothAPIs.dll", SetLastError = true)]
        private static extern IntPtr BluetoothFindFirstRadio(ref BLUETOOTH_FIND_RADIO_PARAMS pbtfrp, out IntPtr phRadio);

        [DllImport("BluetoothAPIs.dll", SetLastError = true)]
        private static extern bool BluetoothFindRadioClose(IntPtr hFind);

        [DllImport("BluetoothAPIs.dll", SetLastError = true)]
        private static extern uint BluetoothGetRadioInfo(IntPtr hRadio, ref BLUETOOTH_RADIO_INFO pRadioInfo);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool DeviceIoControl(
            IntPtr hDevice, uint dwIoControlCode,
            byte[] lpInBuffer, uint nInBufferSize,
            byte[] lpOutBuffer, uint nOutBufferSize,
            out uint lpBytesReturned, IntPtr lpOverlapped);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool CloseHandle(IntPtr hObject);

        private IntPtr _radio = IntPtr.Zero;
        private ushort _manufacturer = MfgQualcomm;
        private readonly List<byte> _activeInstances = new List<byte>();

        public bool IsActive { get { return _radio != IntPtr.Zero && _activeInstances.Count > 0; } }

        private static bool OpenDefaultRadio(out IntPtr hRadio, out ushort mfg)
        {
            hRadio = IntPtr.Zero;
            mfg = 0;
            try
            {
                var fp = new BLUETOOTH_FIND_RADIO_PARAMS { dwSize = (uint)Marshal.SizeOf(typeof(BLUETOOTH_FIND_RADIO_PARAMS)) };
                IntPtr hFind = BluetoothFindFirstRadio(ref fp, out hRadio);
                if (hFind == IntPtr.Zero || hRadio == IntPtr.Zero) return false;
                BluetoothFindRadioClose(hFind);
                var info = new BLUETOOTH_RADIO_INFO { dwSize = (uint)Marshal.SizeOf(typeof(BLUETOOTH_RADIO_INFO)) };
                if (BluetoothGetRadioInfo(hRadio, ref info) == 0)
                {
                    mfg = info.manufacturer;
                }
                return true;
            }
            catch
            {
                if (hRadio != IntPtr.Zero) { CloseHandle(hRadio); hRadio = IntPtr.Zero; }
                return false;
            }
        }

        public static bool Probe()
        {
            IntPtr h;
            ushort mfg;
            if (!OpenDefaultRadio(out h, out mfg)) return false;
            CloseHandle(h);
            return mfg == MfgQualcomm || mfg == MfgAtheros;
        }

        private bool SendVendorCmd(ushort opcode, byte[] parameters, out int win32Err)
        {
            win32Err = 0;
            int pLen = parameters != null ? parameters.Length : 0;
            // BTH_VENDOR_SPECIFIC_COMMAND:
            //   uint32 ManufacturerId (4)
            //   byte   LmpVersion (1)
            //   byte   MatchAnySinglePattern (1)
            //   uint16 Opcode (2)
            //   byte   TotalParameterLength (1)
            //   byte[] Parameters (pLen)
            byte[] inBuf = new byte[9 + pLen];
            uint mfgId = _manufacturer != 0 ? _manufacturer : MfgQualcomm;
            inBuf[0] = (byte)(mfgId & 0xFF);
            inBuf[1] = (byte)((mfgId >> 8) & 0xFF);
            inBuf[2] = (byte)((mfgId >> 16) & 0xFF);
            inBuf[3] = (byte)((mfgId >> 24) & 0xFF);
            inBuf[4] = 0; // LmpVersion
            inBuf[5] = 1; // MatchAnySinglePattern
            inBuf[6] = (byte)(opcode & 0xFF);
            inBuf[7] = (byte)((opcode >> 8) & 0xFF);
            inBuf[8] = (byte)pLen;
            if (pLen > 0) System.Buffer.BlockCopy(parameters, 0, inBuf, 9, pLen);

            byte[] outBuf = new byte[256];
            uint ret;
            bool ok = DeviceIoControl(_radio, IOCTL_BTH_HCI_VENDOR_COMMAND, inBuf, (uint)inBuf.Length, outBuf, (uint)outBuf.Length, out ret, IntPtr.Zero);
            if (!ok)
            {
                win32Err = Marshal.GetLastWin32Error();
                return false;
            }
            return true;
        }

        public Dictionary<string, object> StartSlots(List<RawAdvSlot> slots, ushort intervalUnits)
        {
            StopAll();
            if (slots == null || slots.Count == 0) throw new ArgumentException("qualcomm-hci: no slots provided");
            if (intervalUnits < 0x20) intervalUnits = 0x50;

            ushort mfg;
            if (!OpenDefaultRadio(out _radio, out mfg))
            {
                throw new Exception("qualcomm-hci: BluetoothFindFirstRadio failed");
            }
            if (mfg != MfgQualcomm && mfg != MfgAtheros)
            {
                CloseHandle(_radio);
                _radio = IntPtr.Zero;
                throw new Exception("qualcomm-hci: Bluetooth radio changed or unsupported");
            }
            _manufacturer = mfg;

            var started = new List<string>();
            int count = Math.Min(slots.Count, 4);
            for (int i = 0; i < count; i++)
            {
                byte inst = (byte)(i + 1);
                var s = slots[i];
                byte[] adv = s.AdvData ?? new byte[0];
                byte[] sr = s.ScanRspData ?? new byte[0];
                if (adv.Length > 31) throw new ArgumentException("qualcomm-hci: ADV_IND > 31B");
                if (sr.Length > 31) throw new ArgumentException("qualcomm-hci: SCAN_RSP > 31B");

                // Subcommand 0x01: Set Multi-Adv Parameters (24 bytes)
                byte[] pParam = new byte[24];
                pParam[0] = 0x01;
                pParam[1] = (byte)(intervalUnits & 0xFF);
                pParam[2] = (byte)((intervalUnits >> 8) & 0xFF);
                pParam[3] = (byte)(intervalUnits & 0xFF);
                pParam[4] = (byte)((intervalUnits >> 8) & 0xFF);
                pParam[5] = 0x00; // ADV_IND
                if (s.RandomMac != null && s.RandomMac.Length == 6)
                {
                    pParam[6] = 0x01;
                    System.Buffer.BlockCopy(s.RandomMac, 0, pParam, 7, 6);
                }
                else
                {
                    pParam[6] = 0x00;
                }
                pParam[20] = 0x07; // channel map 37/38/39
                pParam[21] = 0x00; // filter policy
                pParam[22] = inst;
                pParam[23] = 0x00; // tx power

                int err;
                if (!SendVendorCmd(OpcodeMultiAdv, pParam, out err))
                {
                    StopAll();
                    throw new Exception(string.Format("qualcomm-hci: SetParam(inst={0}) failed: win32={1}", inst, err));
                }

                // Subcommand 0x02: Set Adv Data (34 bytes: [0x02, len, data[31], inst])
                byte[] pAdv = new byte[34];
                pAdv[0] = 0x02;
                pAdv[1] = (byte)adv.Length;
                if (adv.Length > 0) System.Buffer.BlockCopy(adv, 0, pAdv, 2, adv.Length);
                pAdv[33] = inst;
                if (!SendVendorCmd(OpcodeMultiAdv, pAdv, out err))
                {
                    StopAll();
                    throw new Exception(string.Format("qualcomm-hci: SetAdvData(inst={0}) failed: win32={1}", inst, err));
                }

                // Subcommand 0x03: Set Scan Response Data (34 bytes)
                if (sr.Length > 0)
                {
                    byte[] pSr = new byte[34];
                    pSr[0] = 0x03;
                    pSr[1] = (byte)sr.Length;
                    System.Buffer.BlockCopy(sr, 0, pSr, 2, sr.Length);
                    pSr[33] = inst;
                    if (!SendVendorCmd(OpcodeMultiAdv, pSr, out err))
                    {
                        StopAll();
                        throw new Exception(string.Format("qualcomm-hci: SetScanRsp(inst={0}) failed: win32={1}", inst, err));
                    }
                }

                // Subcommand 0x05: Enable Multi-Adv (3 bytes: [0x05, enable=1, inst])
                if (!SendVendorCmd(OpcodeMultiAdv, new byte[] { 0x05, 0x01, inst }, out err))
                {
                    StopAll();
                    throw new Exception(string.Format("qualcomm-hci: Enable(inst={0}) failed: win32={1}", inst, err));
                }

                _activeInstances.Add(inst);
                started.Add(string.Format("inst{0}(adv={1}B,sr={2}B)", inst, adv.Length, sr.Length));
            }
            return new Dictionary<string, object>
            {
                { "qualcomm_mfg", string.Format("0x{0:X4}", _manufacturer) },
                { "qualcomm_slots", started }
            };
        }

        public bool Rearm()
        {
            if (_radio == IntPtr.Zero || _activeInstances.Count == 0) return false;
            bool ok = true;
            foreach (byte inst in _activeInstances)
            {
                int err;
                if (!SendVendorCmd(OpcodeMultiAdv, new byte[] { 0x05, 0x01, inst }, out err)) ok = false;
            }
            return ok;
        }

        public void StopAll()
        {
            if (_radio != IntPtr.Zero)
            {
                foreach (byte inst in _activeInstances)
                {
                    int err;
                    try { SendVendorCmd(OpcodeMultiAdv, new byte[] { 0x05, 0x00, inst }, out err); } catch { }
                }
                _activeInstances.Clear();
                CloseHandle(_radio);
                _radio = IntPtr.Zero;
            }
            else
            {
                _activeInstances.Clear();
            }
        }
    }

    // Pure Win32 DeviceIoControl client for MediaTek Bluetooth \\.\mtkbtfilter
    // driver interface (IOCTL 0x223418 with BT 5.0 Extended Advertising HCI commands).
    // Zero vendor DLL dependency.
    internal sealed class MediaTekIoctlAdv
    {
        private const string DevicePath = @"\\.\mtkbtfilter";
        private const uint GENERIC_READ = 0x80000000u;
        private const uint GENERIC_WRITE = 0x40000000u;
        private const uint OPEN_EXISTING = 3u;
        private const uint FILE_ATTRIBUTE_NORMAL = 0x80u;
        private const uint IoctlHciCmd = 0x223418u;

        private const ushort HciLeSetExtAdvParams = 0x2036;
        private const ushort HciLeSetExtAdvData = 0x2037;
        private const ushort HciLeSetExtScanRspData = 0x2038;
        private const ushort HciLeSetExtAdvEnable = 0x2039;
        private const ushort HciLeRemoveAdvSet = 0x203C;

        private static readonly IntPtr INVALID_HANDLE_VALUE = new IntPtr(-1);

        [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
        private static extern IntPtr CreateFileW(
            string lpFileName, uint dwDesiredAccess, uint dwShareMode, IntPtr lpSecurityAttributes,
            uint dwCreationDisposition, uint dwFlagsAndAttributes, IntPtr hTemplateFile);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool DeviceIoControl(
            IntPtr hDevice, uint dwIoControlCode,
            byte[] lpInBuffer, uint nInBufferSize,
            byte[] lpOutBuffer, uint nOutBufferSize,
            out uint lpBytesReturned, IntPtr lpOverlapped);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool CloseHandle(IntPtr hObject);

        private IntPtr _handle = INVALID_HANDLE_VALUE;
        private readonly List<byte> _activeHandles = new List<byte>();

        public bool IsActive { get { return _handle != INVALID_HANDLE_VALUE && _activeHandles.Count > 0; } }

        public static bool Probe()
        {
            IntPtr h = CreateFileW(DevicePath, GENERIC_READ | GENERIC_WRITE, 0, IntPtr.Zero, OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL, IntPtr.Zero);
            if (h == INVALID_HANDLE_VALUE || h == IntPtr.Zero) return false;
            CloseHandle(h);
            return true;
        }

        private bool SendHciCmd(ushort opcode, byte[] parameters, out int win32Err, out byte hciStatus)
        {
            win32Err = 0;
            hciStatus = 0;
            int pLen = parameters != null ? parameters.Length : 0;
            byte[] inBuf = new byte[4 + pLen];
            inBuf[0] = 0x01; // HCI Command packet indicator
            inBuf[1] = (byte)(opcode & 0xFF);
            inBuf[2] = (byte)((opcode >> 8) & 0xFF);
            inBuf[3] = (byte)pLen;
            if (pLen > 0) System.Buffer.BlockCopy(parameters, 0, inBuf, 4, pLen);

            byte[] outBuf = new byte[0x104];
            uint ret;
            bool ok = DeviceIoControl(_handle, IoctlHciCmd, inBuf, (uint)inBuf.Length, outBuf, (uint)outBuf.Length, out ret, IntPtr.Zero);
            if (!ok)
            {
                win32Err = Marshal.GetLastWin32Error();
                return false;
            }
            // Standard HCI Command Complete event: [0x04, 0x0E, len, numCmds, opLo, opHi, status, ...]
            if (ret >= 7 && outBuf[0] == 0x04 && outBuf[1] == 0x0E)
            {
                hciStatus = outBuf[6];
                return hciStatus == 0;
            }
            if (ret >= 6 && outBuf[0] == 0x0E)
            {
                hciStatus = outBuf[5];
                return hciStatus == 0;
            }
            return true;
        }

        public Dictionary<string, object> StartSlots(List<RawAdvSlot> slots, ushort intervalUnits)
        {
            StopAll();
            if (slots == null || slots.Count == 0) throw new ArgumentException("mediatek-ioctl: no slots provided");
            if (intervalUnits < 0x20) intervalUnits = 0x50;

            _handle = CreateFileW(DevicePath, GENERIC_READ | GENERIC_WRITE, 0, IntPtr.Zero, OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL, IntPtr.Zero);
            if (_handle == INVALID_HANDLE_VALUE || _handle == IntPtr.Zero)
            {
                _handle = INVALID_HANDLE_VALUE;
                throw new Exception(@"mediatek-ioctl: CreateFileW(\\.\mtkbtfilter) failed: win32=" + Marshal.GetLastWin32Error());
            }

            var started = new List<string>();
            int count = Math.Min(slots.Count, 4);
            for (int i = 0; i < count; i++)
            {
                byte advHandle = (byte)(i + 1);
                var s = slots[i];
                byte[] adv = s.AdvData ?? new byte[0];
                byte[] sr = s.ScanRspData ?? new byte[0];

                // HCI_LE_Set_Extended_Advertising_Parameters (25B):
                // props = 0x0013 (legacy ADV_IND: connectable + scannable + legacy)
                byte[] p = new byte[25];
                p[0] = advHandle;
                p[1] = 0x13;
                p[2] = 0x00;
                p[3] = (byte)(intervalUnits & 0xFF);
                p[4] = (byte)((intervalUnits >> 8) & 0xFF);
                p[5] = 0x00;
                p[6] = (byte)(intervalUnits & 0xFF);
                p[7] = (byte)((intervalUnits >> 8) & 0xFF);
                p[8] = 0x00;
                p[9] = 0x07; // channel map 37/38/39
                p[10] = (s.RandomMac != null && s.RandomMac.Length == 6) ? (byte)0x01 : (byte)0x00;
                p[11] = 0x00; // peer addr type
                p[18] = 0x00; // filter policy
                p[19] = 0x7F; // tx power: no preference
                p[20] = 0x01; // primary PHY = LE 1M
                p[21] = 0x00; // max skip
                p[22] = 0x01; // secondary PHY = LE 1M
                p[23] = advHandle; // SID
                p[24] = 0x00; // scan req notify disabled

                int err;
                byte hciSt;
                if (!SendHciCmd(HciLeSetExtAdvParams, p, out err, out hciSt))
                {
                    StopAll();
                    throw new Exception(string.Format("mediatek-ioctl: SetExtAdvParams(h={0}) failed: win32={1} hci=0x{2:X2}", advHandle, err, hciSt));
                }

                byte[] advParams = new byte[4 + adv.Length];
                advParams[0] = advHandle;
                advParams[1] = 0x03; // complete data
                advParams[2] = 0x00; // fragment pref
                advParams[3] = (byte)adv.Length;
                if (adv.Length > 0) System.Buffer.BlockCopy(adv, 0, advParams, 4, adv.Length);
                if (!SendHciCmd(HciLeSetExtAdvData, advParams, out err, out hciSt))
                {
                    StopAll();
                    throw new Exception(string.Format("mediatek-ioctl: SetExtAdvData(h={0}) failed: win32={1} hci=0x{2:X2}", advHandle, err, hciSt));
                }

                if (sr.Length > 0)
                {
                    byte[] srParams = new byte[4 + sr.Length];
                    srParams[0] = advHandle;
                    srParams[1] = 0x03;
                    srParams[2] = 0x00;
                    srParams[3] = (byte)sr.Length;
                    System.Buffer.BlockCopy(sr, 0, srParams, 4, sr.Length);
                    if (!SendHciCmd(HciLeSetExtScanRspData, srParams, out err, out hciSt))
                    {
                        StopAll();
                        throw new Exception(string.Format("mediatek-ioctl: SetExtScanRsp(h={0}) failed: win32={1} hci=0x{2:X2}", advHandle, err, hciSt));
                    }
                }

                byte[] enParams = new byte[] { 0x01, 0x01, advHandle, 0x00, 0x00, 0x00 };
                if (!SendHciCmd(HciLeSetExtAdvEnable, enParams, out err, out hciSt))
                {
                    StopAll();
                    throw new Exception(string.Format("mediatek-ioctl: SetExtAdvEnable(h={0}) failed: win32={1} hci=0x{2:X2}", advHandle, err, hciSt));
                }

                _activeHandles.Add(advHandle);
                started.Add(string.Format("h{0}(adv={1}B,sr={2}B)", advHandle, adv.Length, sr.Length));
            }
            return new Dictionary<string, object>
            {
                { "mediatek_ioctl_device", DevicePath },
                { "mediatek_slots", started }
            };
        }

        public bool Rearm()
        {
            if (_handle == INVALID_HANDLE_VALUE || _activeHandles.Count == 0) return false;
            bool ok = true;
            foreach (byte h in _activeHandles)
            {
                int err;
                byte st;
                if (!SendHciCmd(HciLeSetExtAdvEnable, new byte[] { 0x01, 0x01, h, 0x00, 0x00, 0x00 }, out err, out st)) ok = false;
            }
            return ok;
        }

        public void StopAll()
        {
            if (_handle != INVALID_HANDLE_VALUE && _handle != IntPtr.Zero)
            {
                foreach (byte h in _activeHandles)
                {
                    int err;
                    byte st;
                    try { SendHciCmd(HciLeSetExtAdvEnable, new byte[] { 0x00, 0x01, h, 0x00, 0x00, 0x00 }, out err, out st); } catch { }
                    try { SendHciCmd(HciLeRemoveAdvSet, new byte[] { h }, out err, out st); } catch { }
                }
                _activeHandles.Clear();
                CloseHandle(_handle);
                _handle = INVALID_HANDLE_VALUE;
            }
            else
            {
                _activeHandles.Clear();
            }
        }
    }

    // Decoupled ("枪弹分离") optional Intel Wi-Fi PIE (MurocApi.dll) helper for
    // 5GHz P2P GO preferred channel hints. Loaded only if present on the machine
    // (Intel PROSet or user drivers dir); never bundled and never blocks P2P start.
    internal sealed class IntelPieHelper
    {
        [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
        private static extern IntPtr LoadLibraryW(string lpLibFileName);

        [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Ansi)]
        private static extern IntPtr GetProcAddress(IntPtr hModule, string procName);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool FreeLibrary(IntPtr hModule);

        [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
        private delegate int FnWifiPanPreferredChannel(byte[] cfgBuf, int bufSize);

        [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
        private delegate int FnWifiPanResetChannel();

        private IntPtr _mod = IntPtr.Zero;
        private FnWifiPanPreferredChannel _setPreferred;
        private FnWifiPanResetChannel _resetPreferred;
        private bool _applied;

        public static string LocateDll(string driversDir)
        {
            var sys = new List<string>();
            try
            {
                using (var key = Registry.LocalMachine.OpenSubKey(@"SOFTWARE\Intel\Wireless"))
                {
                    if (key != null)
                    {
                        string binDir = key.GetValue("PROSetBinDir") as string;
                        if (!string.IsNullOrEmpty(binDir))
                        {
                            sys.Add(Path.Combine(binDir, "MurocApi.dll"));
                        }
                    }
                }
            }
            catch { }
            string pf = Environment.GetFolderPath(Environment.SpecialFolder.ProgramFiles);
            sys.Add(Path.Combine(pf, "Intel", "WiFi", "bin", "MurocApi.dll"));
            sys.Add(Path.Combine(pf, "Intel", "Wireless", "bin", "MurocApi.dll"));
            return DriverLocator.Locate("MurocApi.dll", "", driversDir, sys.ToArray());
        }

        public bool TrySetPreferred5GHzChannel(int channel, string driversDir)
        {
            if (channel < 36 || channel > 165) return false;
            try
            {
                string path = LocateDll(driversDir);
                if (string.IsNullOrEmpty(path)) return false;
                if (_mod == IntPtr.Zero)
                {
                    _mod = LoadLibraryW(path);
                    if (_mod == IntPtr.Zero) return false;
                }
                IntPtr pSet = GetProcAddress(_mod, "WifiPanSetPreferredChannelSettings");
                IntPtr pReset = GetProcAddress(_mod, "WifiPanResetPreferredChannelSettings");
                if (pSet == IntPtr.Zero || pReset == IntPtr.Zero) return false;
                _setPreferred = (FnWifiPanPreferredChannel)Marshal.GetDelegateForFunctionPointer(pSet, typeof(FnWifiPanPreferredChannel));
                _resetPreferred = (FnWifiPanResetChannel)Marshal.GetDelegateForFunctionPointer(pReset, typeof(FnWifiPanResetChannel));

                // MurocApi preferred channel request buffer (0x9C bytes, header size=0x9C, channel at offset 8).
                byte[] buf = new byte[0x9C];
                buf[0] = 0x9C;
                buf[4] = 0x01; // enable preferred channel
                buf[8] = (byte)(channel & 0xFF);
                buf[9] = (byte)((channel >> 8) & 0xFF);
                int rc = _setPreferred(buf, buf.Length);
                _applied = (rc == 0);
                return _applied;
            }
            catch
            {
                return false;
            }
        }

        public void TryReset()
        {
            try
            {
                if (_applied && _resetPreferred != null)
                {
                    _resetPreferred();
                }
            }
            catch { }
            _applied = false;
            if (_mod != IntPtr.Zero)
            {
                try { FreeLibrary(_mod); } catch { }
                _mod = IntPtr.Zero;
            }
            _setPreferred = null;
            _resetPreferred = null;
        }
    }

    // Opt-in decoupled dynamic loader for external RealtekBTHuawei.dll on Realtek BT laptops.
    // Never bundles vendor binaries; searches DriverLocator paths and OEM install directories.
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

        public static string LocateDll(string explicitPath, string driversDir = "")
        {
            string pf = Environment.GetFolderPath(Environment.SpecialFolder.ProgramFiles);
            string pfx86 = Environment.GetFolderPath(Environment.SpecialFolder.ProgramFilesX86);
            return DriverLocator.Locate(
                "RealtekBTHuawei.dll",
                explicitPath,
                driversDir,
                Path.Combine(pf, "Huawei", "PCManager", "RealtekBTHuawei.dll"),
                Path.Combine(pfx86, "Huawei", "PCManager", "RealtekBTHuawei.dll"),
                Path.Combine(pf, "HONOR", "PCManager", "RealtekBTHuawei.dll"),
                Path.Combine(pf, "HONOR", "TrustCircle", "RealtekBTHuawei.dll"));
        }

        public Dictionary<string, object> StartSlots(string dllPath, string driversDir, List<RawAdvSlot> slots)
        {
            StopAll();
            string resolved = LocateDll(dllPath, driversDir);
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
        private static readonly RealtekIoctlAdv _realtekIoctlAdv = new RealtekIoctlAdv();
        private static readonly RealtekDllAdv _realtekAdv = new RealtekDllAdv();
        private static readonly QualcommHciAdv _qualcommAdv = new QualcommHciAdv();
        private static readonly MediaTekIoctlAdv _mediatekAdv = new MediaTekIoctlAdv();
        private static readonly IntelPieHelper _intelPie = new IntelPieHelper();
        private static string _activeBackend = "winrt";

        // BLE Scanner state
        private static readonly object ScanLock = new object();
        private static volatile BluetoothLEAdvertisementWatcher _watcher;
        private static bool _scanEmitAll;
        private static readonly ConcurrentDictionary<ulong, long> _recentMatchedAddrs = new ConcurrentDictionary<ulong, long>();

        // BLE GATT Client connections
        private static readonly ConcurrentDictionary<string, GattClientConn> _gattClients = new ConcurrentDictionary<string, GattClientConn>();
        private static int _nextConnId = 0;

        // Wi-Fi Direct Legacy AP GO / Mobile Hotspot fallback / WLAN GC state
        private static readonly object P2pLock = new object();
        private static WiFiDirectAdvertisementPublisher _p2pPub;
        private static WiFiDirectConnectionListener _p2pListener;
        private static readonly List<WiFiDirectDevice> _p2pDevices = new List<WiFiDirectDevice>();
        private static NetworkOperatorTetheringManager _tetheringMgr;
        private static NetworkOperatorTetheringAccessPointConfiguration _originalHotspot;
        private static string _temporarySsid, _temporaryPass;
        private static Guid _gcIfaceGuid = Guid.Empty;
        private static string _gcProfileName = "";
        private static string _gcPreviousProfile;

        static void Main(string[] args)
        {
            if (args.Length == 1 && args[0] == "--clear-request-history")
            {
                // The desktop registers "HShare" as its notification AppID.
                try { Windows.UI.Notifications.ToastNotificationManager.History.Clear("HShare"); }
                catch (Exception) { Environment.ExitCode = 1; }
                return;
            }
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
                    case "p2p_connect_gc":
                        data = CmdP2pConnectGC(req);
                        break;
                    case "p2p_disconnect_gc":
                        data = CmdP2pDisconnectGC();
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

            bool rtkIoctlAvail = false;
            try { rtkIoctlAvail = RealtekIoctlAdv.Probe(); } catch { }

            string rtkPath = "";
            try { rtkPath = RealtekDllAdv.LocateDll(""); } catch { }

            bool qcomAvail = false;
            try { qcomAvail = QualcommHciAdv.Probe(); } catch { }

            bool mtkAvail = false;
            try { mtkAvail = MediaTekIoctlAdv.Probe(); } catch { }

            string piePath = "";
            try { piePath = IntelPieHelper.LocateDll(""); } catch { }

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
                { "realtek_ioctl_available", rtkIoctlAvail },
                { "realtek_dll_available", !string.IsNullOrEmpty(rtkPath) },
                { "realtek_dll_path", rtkPath },
                { "qualcomm_hci_available", qcomAvail },
                { "mediatek_ioctl_available", mtkAvail },
                { "intel_pie_available", !string.IsNullOrEmpty(piePath) },
                { "intel_pie_path", piePath },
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
            string driversDir = GetStr(req, "drivers_dir", "");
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
                    string vendor = "";
                    try { vendor = RadioDetails.Read(WaitOp(BluetoothAdapter.GetDefaultAsync(), 3000)).Vendor; } catch { }
                    if (IntelIoctlAdv.Probe(out v, out api, out p))
                    {
                        effectiveBackend = "intel-ioctl";
                    }
                    else if (RealtekIoctlAdv.Probe() && (vendor == "Realtek" || string.IsNullOrEmpty(vendor)))
                    {
                        effectiveBackend = "realtek-ioctl";
                    }
                    else if (QualcommHciAdv.Probe() && (vendor == "Qualcomm" || string.IsNullOrEmpty(vendor)))
                    {
                        effectiveBackend = "qualcomm-hci";
                    }
                    else if (MediaTekIoctlAdv.Probe() && (vendor == "MediaTek" || string.IsNullOrEmpty(vendor)))
                    {
                        effectiveBackend = "mediatek-ioctl";
                    }
                    else if (!string.IsNullOrEmpty(RealtekDllAdv.LocateDll(realtekDll, driversDir)) &&
                        vendor == "Realtek")
                    {
                        effectiveBackend = "realtek-dll";
                    }
                    else
                    {
                        effectiveBackend = "winrt";
                        result["fallback_reason"] = "no OEM BT multi-adv driver detected";
                    }
                }

                bool isOemBackend = effectiveBackend == "intel-ioctl" ||
                    effectiveBackend == "realtek-ioctl" ||
                    effectiveBackend == "realtek-dll" ||
                    effectiveBackend == "qualcomm-hci" ||
                    effectiveBackend == "mediatek-ioctl";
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
                if (effectiveBackend == "realtek-ioctl")
                {
                    var rtkRes = _realtekIoctlAdv.StartSlots(oemSlots, (ushort)intervalUnits);
                    foreach (var kv in rtkRes) result[kv.Key] = kv.Value;
                    _activeBackend = "realtek-ioctl";
                    result["backend_used"] = "realtek-ioctl";
                    return result;
                }
                if (effectiveBackend == "realtek-dll")
                {
                    var rtkRes = _realtekAdv.StartSlots(realtekDll, driversDir, oemSlots);
                    foreach (var kv in rtkRes) result[kv.Key] = kv.Value;
                    _activeBackend = "realtek-dll";
                    result["backend_used"] = "realtek-dll";
                    return result;
                }
                if (effectiveBackend == "qualcomm-hci")
                {
                    var qcRes = _qualcommAdv.StartSlots(oemSlots, (ushort)intervalUnits);
                    foreach (var kv in qcRes) result[kv.Key] = kv.Value;
                    _activeBackend = "qualcomm-hci";
                    result["backend_used"] = "qualcomm-hci";
                    return result;
                }
                if (effectiveBackend == "mediatek-ioctl")
                {
                    var mtkRes = _mediatekAdv.StartSlots(oemSlots, (ushort)intervalUnits);
                    foreach (var kv in mtkRes) result[kv.Key] = kv.Value;
                    _activeBackend = "mediatek-ioctl";
                    result["backend_used"] = "mediatek-ioctl";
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

        private static bool RearmActiveBackendLocked()
        {
            if (_activeBackend == "intel-ioctl" && _intelAdv.IsActive) return _intelAdv.Rearm();
            if (_activeBackend == "realtek-ioctl" && _realtekIoctlAdv.IsActive) return _realtekIoctlAdv.Rearm();
            if (_activeBackend == "qualcomm-hci" && _qualcommAdv.IsActive) return _qualcommAdv.Rearm();
            if (_activeBackend == "mediatek-ioctl" && _mediatekAdv.IsActive) return _mediatekAdv.Rearm();
            return false;
        }

        private static void ScheduleIntelRearm(int delayMs)
        {
            ThreadPool.QueueUserWorkItem(_ =>
            {
                try
                {
                    if (delayMs > 0) Thread.Sleep(delayMs);
                    bool ok = false;
                    string backend = "";
                    lock (AdvLock)
                    {
                        backend = _activeBackend;
                        ok = RearmActiveBackendLocked();
                    }
                    if (ok)
                    {
                        EmitEvent("log", new Dictionary<string, object> { { "msg", backend + " BLE adv re-armed after GATT event" } });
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
                ok = RearmActiveBackendLocked();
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
            try { _realtekIoctlAdv.StopAll(); } catch (Exception e) { failures.Add("RealtekIOCTL: " + e.Message); }
            try { _realtekAdv.StopAll(); } catch (Exception e) { failures.Add("Realtek: " + e.Message); }
            try { _qualcommAdv.StopAll(); } catch (Exception e) { failures.Add("Qualcomm: " + e.Message); }
            try { _mediatekAdv.StopAll(); } catch (Exception e) { failures.Add("MediaTek: " + e.Message); }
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

        // ------------------------------------------------------------------ Wi-Fi Direct Legacy AP GO / Hotspot Fallback / WLAN GC

        private static bool TryStartHotspotLocked(string ssid, string pass, out string statusOut)
        {
            statusOut = "";
            try
            {
                var profile = NetworkInformation.GetInternetConnectionProfile();
                if (profile == null)
                {
                    var profiles = NetworkInformation.GetConnectionProfiles();
                    if (profiles != null && profiles.Count > 0) profile = profiles[0];
                }
                if (profile == null)
                {
                    statusOut = "no connection profile for tethering";
                    return false;
                }
                var mgr = NetworkOperatorTetheringManager.CreateFromConnectionProfile(profile);
                if (mgr == null)
                {
                    statusOut = "CreateFromConnectionProfile returned null";
                    return false;
                }
                var cap = NetworkOperatorTetheringManager.GetTetheringCapabilityFromConnectionProfile(profile);
                if (cap != TetheringCapability.Enabled)
                {
                    statusOut = "tethering capability=" + cap;
                    return false;
                }

                // Only share credentials generated for this session. Never borrow a user's hotspot.
                if (mgr.TetheringOperationalState != TetheringOperationalState.Off || _tetheringMgr != null)
                {
                    statusOut = "mobile hotspot already in use";
                    return false;
                }
                var original = mgr.GetCurrentAccessPointConfiguration();
                if (original == null || string.IsNullOrEmpty(original.Ssid) || string.IsNullOrEmpty(original.Passphrase))
                {
                    statusOut = "cannot save hotspot configuration";
                    return false;
                }
                _originalHotspot = original;
                _temporarySsid = ssid;
                _temporaryPass = pass;
                _tetheringMgr = mgr;
                var temporary = new NetworkOperatorTetheringAccessPointConfiguration { Ssid = ssid, Passphrase = pass };
                WaitAction(mgr.ConfigureAccessPointAsync(temporary), 5000);
                if (!IsTemporaryHotspot(mgr)) throw new Exception("hotspot configuration changed");
                var result = WaitOp(mgr.StartTetheringAsync(), 10000);
                if (result == null || result.Status != TetheringOperationStatus.Success || !IsTemporaryHotspot(mgr))
                    throw new Exception("StartTethering failed: " + (result == null ? "null" : result.Status.ToString()));
                statusOut = "HotspotStarted";
                return true;
            }
            catch (Exception ex)
            {
                statusOut = "Hotspot error: " + ex.Message;
                ReleaseHotspotLocked();
                return false;
            }
        }

        private static bool IsTemporaryHotspot(NetworkOperatorTetheringManager mgr)
        {
            var cfg = mgr.GetCurrentAccessPointConfiguration();
            return cfg != null && cfg.Ssid == _temporarySsid && cfg.Passphrase == _temporaryPass;
        }

        private static void ReleaseHotspotLocked()
        {
            var mgr = _tetheringMgr;
            if (mgr == null) return;
            try
            {
                if (IsTemporaryHotspot(mgr))
                {
                    if (mgr.TetheringOperationalState != TetheringOperationalState.Off)
                        WaitOp(mgr.StopTetheringAsync(), 5000);
                    if (mgr.TetheringOperationalState != TetheringOperationalState.Off)
                        return; // Keep the snapshot for the next stop or shutdown.
                    if (IsTemporaryHotspot(mgr))
                        WaitAction(mgr.ConfigureAccessPointAsync(_originalHotspot), 3000);
                }
                _tetheringMgr = null;
                _originalHotspot = null;
                _temporarySsid = _temporaryPass = null;
            }
            catch (Exception ex)
            {
                EmitEvent("log", new Dictionary<string, object> { { "msg", "Hotspot cleanup failed: " + ex.Message } });
            }
        }

        private static Dictionary<string, object> CmdP2pStart(Dictionary<string, object> req)
        {
            string ssid = GetStr(req, "ssid", "");
            string pass = GetStr(req, "passphrase", "");
            string driversDir = GetStr(req, "drivers_dir", "");
            if (string.IsNullOrEmpty(ssid))
            {
                string rnd = Guid.NewGuid().ToString("N").Substring(0, 2);
                ssid = "DIRECT-" + rnd + "-HonShare";
            }
            if (string.IsNullOrEmpty(pass) || pass.Length < 8)
            {
                pass = Guid.NewGuid().ToString("N").Substring(0, 16);
            }

            string finalStatus = "";
            string transport = "wfd";
            lock (P2pLock)
            {
                StopP2pLocked();

                // Optional decoupled Intel PIE 5GHz preferred channel hint before starting GO.
                int preCh, preFreq;
                WlanNative.GetCurrentChannelAndFreq(out preCh, out preFreq);
                if (preCh >= 36 && preCh <= 165)
                {
                    try { _intelPie.TrySetPreferred5GHzChannel(preCh, driversDir); } catch { }
                }

                bool wfdStarted = false;
                string wfdErr = "";
                try
                {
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

                    if (_p2pPub.Status == WiFiDirectAdvertisementPublisherStatus.Started)
                    {
                        wfdStarted = true;
                        ssid = _p2pPub.Advertisement.LegacySettings.Ssid;
                        pass = _p2pPub.Advertisement.LegacySettings.Passphrase.Password;
                    }
                    else
                    {
                        wfdErr = finalStatus;
                    }
                }
                catch (Exception ex)
                {
                    wfdErr = ex.Message;
                }

                if (!wfdStarted)
                {
                    // Clean up partial WFD state and fall back to Windows Mobile Hotspot
                    // (NetworkOperatorTetheringManager), matching Honor/Huawei PC Manager.
                    StopP2pLocked();
                    string hsStatus;
                    if (TryStartHotspotLocked(ssid, pass, out hsStatus))
                    {
                        transport = "hotspot";
                        finalStatus = hsStatus + " (wfd fallback: " + wfdErr + ")";
                        EmitEvent("log", new Dictionary<string, object> { { "msg", "P2P GO fell back to Windows Mobile Hotspot: " + finalStatus } });
                    }
                    else
                    {
                        throw new Exception("WiFiDirectAdvertisementPublisher failed (" + wfdErr + ") and Mobile Hotspot fallback failed (" + hsStatus + ")");
                    }
                }
            }

            // Wait up to 3.0s for Windows to bring up the Wi-Fi Direct / Hotspot Virtual Adapter with IPv4 (usually 192.168.137.1)
            string p2pMac = "", goIp = "";
            for (int i = 0; i < 30; i++)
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
                { "status", finalStatus },
                { "transport", transport }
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

        private static Dictionary<string, object> CmdP2pConnectGC(Dictionary<string, object> req)
        {
            string ssid = GetStr(req, "ssid", "");
            string pass = GetStr(req, "passphrase", "");
            int timeoutMs = GetInt(req, "timeout_ms", 15000);

            Guid ifaceGuid;
            string profileName;
            string localIp;
            lock (P2pLock)
            {
                StopGcLocked();
                WlanNative.ConnectGcProfile(ssid, pass, timeoutMs, out ifaceGuid, out profileName, out _gcPreviousProfile, out localIp);
                _gcIfaceGuid = ifaceGuid;
                _gcProfileName = profileName;
            }
            return new Dictionary<string, object>
            {
                { "local_ip", localIp },
                { "ssid", ssid },
                { "profile", profileName },
                { "connected", true }
            };
        }

        private static Dictionary<string, object> CmdP2pDisconnectGC()
        {
            lock (P2pLock)
            {
                StopGcLocked();
            }
            return new Dictionary<string, object> { { "disconnected", true } };
        }

        private static void StopGcLocked()
        {
            if (_gcIfaceGuid != Guid.Empty && !string.IsNullOrEmpty(_gcProfileName))
            {
                WlanNative.DisconnectGcProfile(_gcIfaceGuid, _gcProfileName, _gcPreviousProfile);
            }
            _gcPreviousProfile = null;
            _gcIfaceGuid = Guid.Empty;
            _gcProfileName = "";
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
            ReleaseHotspotLocked();
            try { _intelPie.TryReset(); } catch { }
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
                lock (P2pLock)
                {
                    StopP2pLocked();
                    StopGcLocked();
                }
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

        private static void WaitAction(IAsyncAction action, int timeoutMs)
        {
            var ev = new ManualResetEventSlim(false);
            action.Completed = (info, status) => ev.Set();
            if (!ev.Wait(timeoutMs))
            {
                try { action.Cancel(); } catch { }
                throw new TimeoutException("WinRT async action timed out after " + timeoutMs + "ms");
            }
            if (action.Status == AsyncStatus.Error)
            {
                throw action.ErrorCode ?? new Exception("WinRT async action failed");
            }
            action.GetResults();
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
