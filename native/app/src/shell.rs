//! Native Windows chrome, Explorer integration and non-invasive diagnostics.
use serde_json::{json, Value};
use std::{
    collections::HashMap,
    ffi::{OsStr, OsString},
    fs,
    io::{self, Write},
    mem::size_of,
    os::windows::{
        ffi::{OsStrExt, OsStringExt},
        fs::{MetadataExt, OpenOptionsExt},
    },
    path::{Path, PathBuf},
    ptr::{null, null_mut},
    sync::atomic::{AtomicBool, Ordering},
};
use windows_sys::Win32::{
    Foundation::*,
    Graphics::{Dwm::*, Gdi::*},
    Storage::FileSystem::*,
    System::{Diagnostics::ToolHelp::*, Services::*},
    UI::{
        Controls::{
            SetWindowThemeAttribute, MARGINS, WTA_NONCLIENT, WTA_OPTIONS, WTNCA_NODRAWCAPTION,
            WTNCA_NODRAWICON,
        },
        HiDpi::{GetDpiForWindow, GetSystemMetricsForDpi},
        Shell::*,
        WindowsAndMessaging::*,
    },
};

use crate::tr;

static MICA: AtomicBool = AtomicBool::new(false);
const REFRESH: u32 = WM_APP + 0x3482;
const FRAME_ID: usize = 0x48534852;

pub fn mica() -> bool {
    MICA.load(Ordering::Relaxed)
}

fn wide(s: &OsStr) -> Vec<u16> {
    s.encode_wide().chain(Some(0)).collect()
}

unsafe fn class(hwnd: HWND) -> String {
    let mut buf = [0u16; 256];
    let n = GetClassNameW(hwnd, buf.as_mut_ptr(), buf.len() as i32);
    String::from_utf16_lossy(&buf[..n as usize])
}

fn switch(width: i32, dpi: i32) -> RECT {
    let radius = 94 * dpi / 96;
    RECT {
        left: width / 2 - radius,
        right: width / 2 + radius,
        top: 10 * dpi / 96,
        bottom: 54 * dpi / 96,
    }
}

fn contains(r: RECT, p: POINT) -> bool {
    p.x >= r.left && p.x < r.right && p.y >= r.top && p.y < r.bottom
}

fn button(x: i32, y: i32, width: i32, left: i32, height: i32) -> u32 {
    if x < left || x >= width || y < 0 || y >= height || left < 0 {
        return 0;
    }
    [HTMINBUTTON, HTMAXBUTTON, HTCLOSE][(3 * (x - left) / (width - left)) as usize]
}

unsafe fn caption_button(hwnd: HWND, p: POINT, width: i32, dpi: i32) -> u32 {
    if p.x < width - 180 * dpi / 96 || p.x >= width {
        return 0;
    }
    let mut bounds = RECT::default();
    let mut outer = RECT::default();
    let mut origin = POINT::default();
    if DwmGetWindowAttribute(
        hwnd,
        DWMWA_CAPTION_BUTTON_BOUNDS as u32,
        (&raw mut bounds).cast(),
        size_of::<RECT>() as u32,
    ) != 0
        || bounds.right <= bounds.left
        || GetWindowRect(hwnd, &mut outer) == 0
        || ClientToScreen(hwnd, &mut origin) == 0
    {
        return 0;
    }
    button(
        p.x,
        p.y,
        width,
        bounds.left + outer.left - origin.x,
        bounds.bottom - bounds.top,
    )
}

unsafe fn clipped(child: HWND, width: i32, height: i32, dpi: i32, main: bool) -> bool {
    let region = CreateRectRgn(0, 60 * dpi / 96, width, height);
    if region.is_null() {
        return false;
    }
    let include = |r: RECT| {
        let part = CreateRectRgn(r.left, r.top, r.right, r.bottom);
        if part.is_null() {
            return false;
        }
        let ok = CombineRgn(region, region, part, RGN_OR) != 0;
        DeleteObject(part);
        ok
    };
    let brand = RECT {
        left: 14 * dpi / 96,
        top: 8 * dpi / 96,
        right: 148 * dpi / 96,
        bottom: 56 * dpi / 96,
    };
    if include(brand)
        && (!main || include(switch(width, dpi)))
        && SetWindowRgn(child, region, 1) != 0
    {
        // Only successful SetWindowRgn transfers ownership to USER32.
        return true;
    }
    DeleteObject(region);
    false
}

// Wry embeds WebView2 inside its own child HWND. Clipping only the Chromium
// grandchild leaves an invisible input surface above the native buttons.
unsafe fn clip(hwnd: HWND, dpi: i32, main: bool) {
    let mut r = RECT::default();
    if GetClientRect(hwnd, &mut r) == 0 || r.right <= 0 || r.bottom <= 0 {
        return;
    }
    let mut child = GetWindow(hwnd, GW_CHILD);
    while !child.is_null() {
        if matches!(class(child).as_str(), "WRY_WEBVIEW" | "Chrome_WidgetWin_0")
            && clipped(child, r.right, r.bottom, dpi, main)
        {
            break;
        }
        child = GetWindow(child, GW_HWNDNEXT);
    }
}
unsafe fn extend(hwnd: HWND, dpi: i32) {
    let top = MARGINS {
        cyTopHeight: 40 * dpi / 96,
        ..Default::default()
    };
    DwmExtendFrameIntoClientArea(hwnd, &top);
    PostMessageW(hwnd, REFRESH, 0, 0);
}

unsafe fn paths(drop: HDROP) -> Vec<PathBuf> {
    let count = DragQueryFileW(drop, u32::MAX, null_mut(), 0);
    let mut files = vec![];
    for i in 0..count {
        let count = DragQueryFileW(drop, i, null_mut(), 0);
        if count == 0 {
            continue;
        }
        let mut path = vec![0u16; count as usize + 1];
        let n = DragQueryFileW(drop, i, path.as_mut_ptr(), count + 1);
        if n > 0 {
            files.push(PathBuf::from(OsString::from_wide(&path[..n as usize])))
        }
    }
    DragFinish(drop);
    files
}

unsafe extern "system" fn caption(
    hwnd: HWND,
    msg: u32,
    wp: WPARAM,
    lp: LPARAM,
    id: usize,
    data: usize,
) -> LRESULT {
    // SetWindowSubclass is thread-affine. The main window owns one cloned
    // handle until WM_NCDESTROY, while panels need no reference data.
    let main = data != 0;
    match msg {
        WM_NCDESTROY => {
            RemoveWindowSubclass(hwnd, Some(caption), id);
            if main {
                drop(Box::from_raw(data as *mut tauri::WebviewWindow));
            }
        }
        WM_CONTEXTMENU | WM_NCRBUTTONDOWN | WM_NCRBUTTONUP | WM_NCRBUTTONDBLCLK => return 0,
        WM_NCCALCSIZE if wp != 0 && lp != 0 => {
            // Keep the system's side and bottom frame. Recover just the caption,
            // preserving the extra top border when maximized.
            let rect = lp as *mut RECT;
            let mut top = (*rect).top;
            DefWindowProcW(hwnd, msg, wp, lp);
            if IsZoomed(hwnd) != 0 {
                let dpi = GetDpiForWindow(hwnd);
                top += GetSystemMetricsForDpi(SM_CYSIZEFRAME, dpi)
                    + GetSystemMetricsForDpi(SM_CXPADDEDBORDER, dpi);
            }
            (*rect).top = top;
            return 0;
        }
        WM_SIZE | WM_SHOWWINDOW | WM_PARENTNOTIFY => {
            if msg != WM_PARENTNOTIFY || wp as u16 == WM_CREATE as u16 {
                PostMessageW(hwnd, REFRESH, 0, 0);
            }
        }
        WM_DPICHANGED | WM_ACTIVATE => {
            let dpi = if msg == WM_DPICHANGED {
                (wp & 0xffff) as i32
            } else {
                GetDpiForWindow(hwnd) as i32
            };
            extend(hwnd, dpi);
        }
        REFRESH => {
            clip(hwnd, GetDpiForWindow(hwnd) as i32, main);
            return 0;
        }
        WM_DROPFILES if main => {
            let win = (*(data as *const tauri::WebviewWindow)).clone();
            let files = paths(wp as HDROP);
            if !files.is_empty() {
                crate::dropped(&win, files)
            }
            return 0;
        }
        WM_NCMOUSEMOVE | WM_NCMOUSELEAVE | WM_NCLBUTTONDOWN | WM_NCLBUTTONUP
        | WM_NCLBUTTONDBLCLK | WM_NCHITTEST => {
            let mut hit = 0;
            if DwmDefWindowProc(hwnd, msg, wp, lp, &mut hit) != 0
                && (msg != WM_NCHITTEST || !matches!(hit as u32, HTCLIENT | HTNOWHERE))
            {
                return hit;
            }
            if msg == WM_NCHITTEST {
                let dpi = GetDpiForWindow(hwnd) as i32;
                let mut p = POINT {
                    x: lp as i16 as i32,
                    y: (lp >> 16) as i16 as i32,
                };
                let mut client = RECT::default();
                if ScreenToClient(hwnd, &mut p) != 0
                    && GetClientRect(hwnd, &mut client) != 0
                    && p.y >= 0
                    && p.y < 60 * dpi / 96
                {
                    let width = client.right;
                    if IsZoomed(hwnd) == 0 && p.y < 5 * dpi / 96 {
                        let edge = 6 * dpi / 96;
                        return if p.x < edge {
                            HTTOPLEFT
                        } else if p.x >= width - edge {
                            HTTOPRIGHT
                        } else {
                            HTTOP
                        } as isize;
                    }
                    let btn = caption_button(hwnd, p, width, dpi);
                    if btn != 0 {
                        return btn as isize;
                    }
                    if main && contains(switch(width, dpi), p) {
                        return HTCLIENT as isize;
                    }
                    if p.x >= 0 && p.x < width {
                        return HTCAPTION as isize;
                    }
                }
            }
        }
        _ => {}
    }
    DefSubclassProc(hwnd, msg, wp, lp)
}

/// Call on the UI thread after Tauri has installed its own host procedure.
pub fn frame(window: &tauri::WebviewWindow) {
    let Ok(handle) = window.hwnd() else { return };
    let hwnd = handle.0 as HWND;
    let main = window.label() == "main";
    unsafe {
        if GetWindowLongW(hwnd, GWL_STYLE) as u32 & WS_CAPTION != WS_CAPTION
            || GetWindowSubclass(hwnd, Some(caption), FRAME_ID, &mut 0) != 0
        {
            return;
        }
        let data = if main {
            Box::into_raw(Box::new(window.clone())) as usize
        } else {
            0
        };
        if SetWindowSubclass(hwnd, Some(caption), FRAME_ID, data) == 0 {
            if main {
                drop(Box::from_raw(data as *mut tauri::WebviewWindow));
            }
            return;
        }
        if main {
            DragAcceptFiles(hwnd, 1);
        }
        let bits = WTNCA_NODRAWCAPTION | WTNCA_NODRAWICON;
        let opt = WTA_OPTIONS {
            dwFlags: bits,
            dwMask: bits,
        };
        SetWindowThemeAttribute(
            hwnd,
            WTA_NONCLIENT,
            (&raw const opt).cast(),
            size_of::<WTA_OPTIONS>() as u32,
        );
        let backdrop = DWMSBT_MAINWINDOW;
        let enabled = DwmSetWindowAttribute(
            hwnd,
            DWMWA_SYSTEMBACKDROP_TYPE as u32,
            (&raw const backdrop).cast(),
            size_of::<i32>() as u32,
        ) == 0;
        if main {
            MICA.store(enabled, Ordering::Relaxed)
        }
        SetWindowPos(
            hwnd,
            null_mut(),
            0,
            0,
            0,
            0,
            SWP_FRAMECHANGED | SWP_NOMOVE | SWP_NOSIZE | SWP_NOZORDER | SWP_NOACTIVATE,
        );
        extend(hwnd, GetDpiForWindow(hwnd) as i32);
    }
}

fn covers(client: RECT, screen: RECT) -> bool {
    screen.right > screen.left
        && screen.bottom > screen.top
        && client.left <= screen.left
        && client.top <= screen.top
        && client.right >= screen.right
        && client.bottom >= screen.bottom
}
unsafe extern "system" fn check_fullscreen(hwnd: HWND, _: LPARAM) -> i32 {
    if IsWindowVisible(hwnd) == 0 {
        return 1;
    }
    let mut w = WINDOWINFO {
        cbSize: size_of::<WINDOWINFO>() as u32,
        ..Default::default()
    };
    if GetWindowInfo(hwnd, &mut w) == 0
        || w.dwStyle & WS_MINIMIZE != 0
        || w.dwExStyle & (WS_EX_TRANSPARENT | WS_EX_NOACTIVATE) != 0
    {
        return 1;
    }
    let mut info = MONITORINFO {
        cbSize: size_of::<MONITORINFO>() as u32,
        ..Default::default()
    };
    if GetMonitorInfoW(MonitorFromWindow(hwnd, MONITOR_DEFAULTTONEAREST), &mut info) == 0
        || !covers(w.rcClient, info.rcMonitor)
    {
        return 1;
    }
    let mut pid = 0;
    GetWindowThreadProcessId(hwnd, &mut pid);
    if pid == 0
        || pid == std::process::id()
        || matches!(
            class(hwnd).as_str(),
            "Progman" | "WorkerW" | "Shell_TrayWnd" | "Shell_SecondaryTrayWnd"
        )
    {
        return 1;
    }
    let mut cloaked = 0u32;
    DwmGetWindowAttribute(hwnd, DWMWA_CLOAKED as u32, (&raw mut cloaked).cast(), 4);
    i32::from(cloaked != 0)
}
pub fn fullscreen() -> bool {
    // Prefer a silent notification if desktop enumeration itself fails.
    unsafe { EnumWindows(Some(check_fullscreen), 0) == 0 }
}

#[derive(Default)]
struct Check {
    conflicts: Vec<String>,
    trays: Vec<String>,
    warning: &'static str,
}
impl Check {
    fn observe(&mut self, exe: &str, service: &str) {
        let name = exe.to_ascii_lowercase();
        let svc = service.to_ascii_lowercase();
        match name.as_str() {
            "hnofficecentertray.exe"
            | "pcmanagertray.exe"
            | "pcmanagermainservice.exe"
            | "honorworkstation.exe"
            | "hnworkstationlauncher.exe"
            | "hnnetworksharingtray.exe"
            | "hwshareui.exe"
            | "hihonornote.exe" => {
                self.trays.push(exe.to_owned());
                return;
            }
            "hntrustcircleservice.exe"
            | "hiconnectivityservice.exe"
            | "nearbyservice.exe"
            | "matebookservice.exe"
            | "hwdistributedmainservice.exe"
            | "distributedfileservice.exe"
            | "hnrsmservice.exe"
            | "honorshare.exe"
            | "honorconnect.exe" => {}
            _ => {
                if ![
                    "(matebookservice)",
                    "(hwdistributedmainservice)",
                    "(distributedfileservice)",
                    "(hnrsmservice)",
                    "(hntrustcircleservice)",
                    "(hiconnectivityservice)",
                    "(nearbyservice)",
                ]
                .iter()
                .any(|token| svc.contains(token))
                {
                    return;
                }
            }
        }
        self.conflicts.push(if service.is_empty() {
            exe.to_owned()
        } else if exe.is_empty() {
            service.to_owned()
        } else {
            format!("{service} · {exe}")
        });
    }
    fn value(self) -> Value {
        json!({"Windows":true,"Conflicts":self.conflicts,"Trays":self.trays,"Warning":self.warning})
    }
}

struct Manager(SC_HANDLE);
impl Drop for Manager {
    fn drop(&mut self) {
        unsafe {
            CloseServiceHandle(self.0);
        }
    }
}

unsafe fn services() -> Option<HashMap<u32, Vec<String>>> {
    let handle = OpenSCManagerW(null(), null(), SC_MANAGER_ENUMERATE_SERVICE);
    if handle.is_null() {
        return None;
    }
    let manager = Manager(handle);
    let mut result = HashMap::<u32, Vec<String>>::new();
    // Service entries contain pointers into the same aligned 256 KiB buffer.
    let mut buf = vec![0u64; 32768];
    let mut resume = 0;
    loop {
        let mut count = 0;
        let ok = EnumServicesStatusExW(
            manager.0,
            SC_ENUM_PROCESS_INFO,
            SERVICE_WIN32,
            SERVICE_ACTIVE,
            buf.as_mut_ptr().cast(),
            (buf.len() * 8) as u32,
            &mut 0,
            &mut count,
            &mut resume,
            null(),
        );
        if ok == 0 && (GetLastError() != ERROR_MORE_DATA || count == 0) {
            return None;
        }
        let rows = std::slice::from_raw_parts(
            buf.as_ptr().cast::<ENUM_SERVICE_STATUS_PROCESSW>(),
            count as usize,
        );
        for row in rows {
            let pid = row.ServiceStatusProcess.dwProcessId;
            if pid == 0 {
                continue;
            }
            let display = windows::core::PWSTR(row.lpDisplayName)
                .to_string()
                .unwrap_or_default();
            let name = windows::core::PWSTR(row.lpServiceName)
                .to_string()
                .unwrap_or_default();
            result
                .entry(pid)
                .or_default()
                .push(format!("{display} ({name})"));
        }
        if ok != 0 {
            return Some(result);
        }
    }
}
pub fn inspect() -> Value {
    let mut check = Check::default();
    unsafe {
        let snapshot = CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0);
        if snapshot == INVALID_HANDLE_VALUE {
            check.warning = tr(
                "无法读取进程列表，请手动检查",
                "Could not read the process list. Check manually.",
            );
            return check.value();
        }
        let names = services().unwrap_or_else(|| {
            check.warning = tr(
                "未能读取服务名称，仅显示已知进程",
                "Service names unavailable. Showing known processes only.",
            );
            HashMap::new()
        });
        let mut p = PROCESSENTRY32W {
            dwSize: size_of::<PROCESSENTRY32W>() as u32,
            ..Default::default()
        };
        let mut ok = Process32FirstW(snapshot, &mut p);
        while ok != 0 {
            let exe =
                String::from_utf16_lossy(p.szExeFile.split(|u| *u == 0).next().unwrap_or_default());
            if let Some(services) = names.get(&p.th32ProcessID) {
                for service in services {
                    check.observe(&exe, service)
                }
            } else {
                check.observe(&exe, "")
            }
            ok = Process32NextW(snapshot, &mut p);
        }
        if GetLastError() != ERROR_NO_MORE_FILES {
            check.warning = tr(
                "进程检查未完成，请手动确认",
                "Process check incomplete. Check manually.",
            );
        }
        CloseHandle(snapshot);
    }
    check.value()
}

fn console_error(n: u32) -> String {
    match n {
        ERROR_CANCELLED => tr(
            "已取消管理员授权，未打开 Windows 服务",
            "Administrator prompt cancelled. Services did not open.",
        )
        .into(),
        ERROR_ACCESS_DENIED | ERROR_ELEVATION_REQUIRED => tr(
            "权限不足，无法打开 Windows 服务。请联系电脑管理员",
            "Access denied. Contact your administrator to open Services.",
        )
        .into(),
        _ => format!(
            "{} {}",
            tr(
                "无法打开 Windows 服务，可按 Win + R 输入 services.msc。",
                "Could not open Services. Press Win + R and enter services.msc."
            ),
            io::Error::from_raw_os_error(n as i32)
        ),
    }
}
pub fn open_services() -> Result<(), String> {
    // Only this user-requested command may open MMC. Never accept an executable,
    // console path, arguments or a shell verb from the webview.
    let mut buf = [0u16; 32768];
    let n = unsafe {
        windows_sys::Win32::System::SystemInformation::GetSystemDirectoryW(
            buf.as_mut_ptr(),
            buf.len() as u32,
        )
    } as usize;
    if n == 0 || n >= buf.len() {
        return Err(tr(
            "无法定位 Windows 系统目录",
            "Cannot locate the Windows system folder",
        )
        .into());
    }
    let dir = PathBuf::from(OsString::from_wide(&buf[..n]));
    let mmc = dir.join("mmc.exe");
    let console = dir.join("services.msc");
    let err = match std::process::Command::new(&mmc)
        .arg(&console)
        .current_dir(&dir)
        .spawn()
    {
        Ok(_) => return Ok(()),
        Err(e) => e.raw_os_error().unwrap_or_default() as u32,
    };
    if err != ERROR_ELEVATION_REQUIRED {
        return Err(console_error(err));
    }
    let mut args = OsString::from("\"");
    args.push(&console);
    args.push("\"");
    unsafe {
        SetLastError(0);
        let result = ShellExecuteW(
            null_mut(),
            windows_sys::w!("runas"),
            wide(mmc.as_os_str()).as_ptr(),
            wide(&args).as_ptr(),
            buf.as_ptr(),
            SW_SHOWNORMAL,
        ) as usize;
        if result > 32 {
            return Ok(());
        }
        let last = GetLastError();
        Err(console_error(if last == 0 { result as u32 } else { last }))
    }
}

const ICON: &[u8] = include_bytes!("../../../desktop/folder.ico");
fn shell_file(path: &Path, bytes: &[u8]) -> io::Result<()> {
    fs::OpenOptions::new()
        .create_new(true)
        .write(true)
        .attributes(FILE_ATTRIBUTE_HIDDEN | FILE_ATTRIBUTE_SYSTEM)
        .open(path)?
        .write_all(bytes)
}

pub fn decorate(dir: &Path) -> io::Result<()> {
    let Some(home) = std::env::var_os("USERPROFILE").filter(|v| !v.is_empty()) else {
        return Ok(());
    };
    decorate_default(dir, Path::new(&home))
}
fn decorate_default(dir: &Path, home: &Path) -> io::Result<()> {
    let downloads = home.join("Downloads");
    let inbox = downloads.join("HShare");
    // Use only the constructed default path, even for an equivalent input.
    if !dir
        .components()
        .map(|c| c.as_os_str().to_ascii_lowercase())
        .eq(inbox
            .components()
            .map(|c| c.as_os_str().to_ascii_lowercase()))
    {
        return Ok(());
    }
    for path in [&downloads, &inbox] {
        if let Err(e) = fs::create_dir(path) {
            if e.kind() != io::ErrorKind::AlreadyExists {
                return Err(e);
            }
        }
        let attrs = fs::symlink_metadata(path)?.file_attributes();
        if attrs & (FILE_ATTRIBUTE_REPARSE_POINT | FILE_ATTRIBUTE_DIRECTORY)
            != FILE_ATTRIBUTE_DIRECTORY
        {
            return Ok(());
        }
    }
    let ini = inbox.join("desktop.ini");
    match fs::symlink_metadata(&ini) {
        Ok(_) => return Ok(()),
        Err(e) if e.kind() == io::ErrorKind::NotFound => {}
        Err(e) => return Err(e),
    }
    match shell_file(&inbox.join("HShare-folder.ico"), ICON) {
        Ok(()) => {}
        Err(e) if e.kind() == io::ErrorKind::AlreadyExists => return Ok(()),
        Err(e) => return Err(e),
    }
    shell_file(
        &ini,
        b"[.ShellClassInfo]\r\nIconResource=HShare-folder.ico,0\r\n",
    )?;
    let path = wide(inbox.as_os_str());
    unsafe {
        let attrs = GetFileAttributesW(path.as_ptr());
        if attrs == INVALID_FILE_ATTRIBUTES
            || SetFileAttributesW(path.as_ptr(), attrs | FILE_ATTRIBUTE_READONLY) == 0
        {
            return Err(io::Error::last_os_error());
        }
        SHChangeNotify(
            SHCNE_UPDATEITEM as i32,
            SHCNF_PATHW,
            path.as_ptr().cast(),
            null(),
        );
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn caption_regions() {
        for dpi in [96, 120, 144, 192] {
            let width = 980 * dpi / 96;
            let left = width - 139 * dpi / 96;
            let height = 29 * dpi / 96;
            let region = switch(width, dpi);
            assert!(contains(
                region,
                POINT {
                    x: width / 2,
                    y: 48 * dpi / 96
                }
            ));
            assert!(!contains(
                region,
                POINT {
                    x: width / 2,
                    y: 56 * dpi / 96
                }
            ));
            assert!(!contains(
                region,
                POINT {
                    x: width / 2 + 110 * dpi / 96,
                    y: 32 * dpi / 96
                }
            ));
            for (offset, expected) in [
                (23, HTCLOSE),
                (69, HTMAXBUTTON),
                (115, HTMINBUTTON),
                (170, 0),
            ] {
                let x = width - offset * dpi / 96;
                assert_eq!(button(x, 15 * dpi / 96, width, left, height), expected);
                assert_eq!(button(x, height, width, left, height), 0);
            }
        }
    }
    #[test]
    fn monitor_bounds() {
        let screen = RECT {
            left: -1920,
            top: -180,
            right: 0,
            bottom: 900,
        };
        assert!(covers(screen, screen));
        assert!(covers(
            RECT {
                left: -1921,
                top: -181,
                right: 1,
                bottom: 901
            },
            screen
        ));
        assert!(!covers(
            RECT {
                bottom: 860,
                ..screen
            },
            screen
        ));
        assert!(!covers(
            RECT {
                top: -150,
                ..screen
            },
            screen
        ));
        assert!(!covers(screen, RECT::default()));
    }
    #[test]
    fn process_filter() {
        let mut c = Check::default();
        c.observe("svchost.exe", "Share (NearbyService)");
        c.observe("PCManagerTray.exe", "");
        c.observe("HwShareUI.exe", "");
        c.observe("HonorShare.exe", "");
        c.observe("DistributedFileService.exe", "");
        c.observe("app.exe", "Unrelated (AnotherNearbyService)");
        assert_eq!(
            c.conflicts,
            [
                "Share (NearbyService) · svchost.exe",
                "HonorShare.exe",
                "DistributedFileService.exe"
            ]
        );
        assert_eq!(c.trays, ["PCManagerTray.exe", "HwShareUI.exe"]);
    }
    #[test]
    fn nested_default_uses_explorer_icon() {
        let tmp = tempfile::tempdir().unwrap();
        let dir = tmp.path().join("Downloads/HShare");
        decorate_default(&dir, tmp.path()).unwrap();
        assert_eq!(fs::read(dir.join("HShare-folder.ico")).unwrap(), ICON);
        assert_eq!(
            fs::read_to_string(dir.join("desktop.ini")).unwrap(),
            "[.ShellClassInfo]\r\nIconResource=HShare-folder.ico,0\r\n"
        );
        decorate_default(&dir, tmp.path()).unwrap();
    }
    #[test]
    fn custom_folder_unchanged() {
        let tmp = tempfile::tempdir().unwrap();
        let custom = tmp.path().join("Custom");
        decorate_default(&custom, tmp.path()).unwrap();
        assert!(!custom.exists());
        let inbox = tmp.path().join(r"Downloads\HShare");
        fs::create_dir_all(&inbox).unwrap();
        let ini = inbox.join("desktop.ini");
        fs::write(&ini, "custom").unwrap();
        decorate_default(&inbox, tmp.path()).unwrap();
        assert_eq!(fs::read_to_string(&ini).unwrap(), "custom");
        assert!(!inbox.join("HShare-folder.ico").exists());
    }
}
