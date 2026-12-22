Unicode true
!include "MUI2.nsh"
!include "LogicLib.nsh"

!ifndef APP_NAME
  !define APP_NAME "HShare"
!endif
!define UNINSTALL_KEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\${APP_NAME}"

Name "${APP_NAME} ${VERSION}"
OutFile "${SETUP_FILE}"
InstallDir "$LOCALAPPDATA\Programs\HShare"
InstallDirRegKey HKCU "${UNINSTALL_KEY}" "InstallLocation"
RequestExecutionLevel user
SetCompressor /SOLID lzma
ShowInstDetails show
ShowUninstDetails show
VIProductVersion "${VERSION}.0"
VIAddVersionKey /LANG=2052 "ProductName" "HShare"
VIAddVersionKey /LANG=2052 "FileDescription" "HShare 安装程序"
VIAddVersionKey /LANG=2052 "FileVersion" "${VERSION}"
VIAddVersionKey /LANG=2052 "LegalCopyright" "HShare contributors"

!define MUI_ICON "${PAYLOAD}\icon.ico"
!define MUI_UNICON "${PAYLOAD}\icon.ico"
!define MUI_ABORTWARNING
!define MUI_PAGE_CUSTOMFUNCTION_LEAVE CheckDirectory
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "SimpChinese"

!macro RequireWritableFile FILE
  ${If} ${FileExists} "$INSTDIR\${FILE}"
    System::Call 'kernel32::CreateFileW(w "$INSTDIR\${FILE}", i 0x40000000, i 7, p 0, i 3, i 0x00200000, p 0) p .r0'
    ${If} $0 == -1
      MessageBox MB_ICONSTOP "无法更新或移除 ${FILE}。请从托盘退出 HShare 并检查文件权限后重试。" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
    System::Call 'kernel32::CloseHandle(p r0)'
  ${EndIf}
!macroend

Function CheckDirectory
  ReadRegStr $0 HKCU "${UNINSTALL_KEY}" "InstallLocation"
  ${If} $0 != ""
    ${If} $0 != $INSTDIR
      MessageBox MB_ICONSTOP "升级将使用现有安装目录：$0。若要更换位置，请先从 Windows 设置卸载旧版，再运行安装程序。" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
    Return
  ${EndIf}
  FindFirst $0 $1 "$INSTDIR\*"
  ${DoWhile} $1 != ""
    ${If} $1 != "."
    ${AndIf} $1 != ".."
      FindClose $0
      MessageBox MB_ICONSTOP "请选择一个新目录或空目录，避免覆盖已有文件。" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
    FindNext $0 $1
  ${Loop}
  FindClose $0
  ClearErrors
FunctionEnd

Section "HShare"
  SetShellVarContext current
  Call CheckDirectory
  !insertmacro RequireWritableFile "HShare.exe"
  !insertmacro RequireWritableFile "honshare-winrt.exe"
  !insertmacro RequireWritableFile "hshare_lan.dll"
  SetOutPath "$INSTDIR"
  File "${PAYLOAD}\HShare.exe"
  File "${PAYLOAD}\honshare-winrt.exe"
  File "${PAYLOAD}\hshare_lan.dll"
  File "${PAYLOAD}\icon.ico"
  File "${PAYLOAD}\HShare-source.zip"
  File "${PAYLOAD}\GPL-3.0.txt"
  File "${PAYLOAD}\HuaweiShare-NOTICE.txt"
  File "${PAYLOAD}\README.md"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  CreateShortcut "$SMPROGRAMS\${APP_NAME}.lnk" "$INSTDIR\HShare.exe"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "DisplayName" "${APP_NAME}"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "DisplayIcon" "$INSTDIR\HShare.exe"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "${UNINSTALL_KEY}" "UninstallString" '$\"$INSTDIR\Uninstall.exe$\"'
  WriteRegDWORD HKCU "${UNINSTALL_KEY}" "NoModify" 1
  WriteRegDWORD HKCU "${UNINSTALL_KEY}" "NoRepair" 1
SectionEnd

Section "Uninstall"
  SetShellVarContext current
  ReadRegStr $0 HKCU "${UNINSTALL_KEY}" "InstallLocation"
  ${If} $0 != $INSTDIR
    MessageBox MB_ICONSTOP "当前目录与已登记的安装目录不符。" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
  !insertmacro RequireWritableFile "HShare.exe"
  !insertmacro RequireWritableFile "honshare-winrt.exe"
  !insertmacro RequireWritableFile "hshare_lan.dll"
  Delete "$INSTDIR\HShare.exe"
  Delete "$INSTDIR\honshare-winrt.exe"
  Delete "$INSTDIR\hshare_lan.dll"
  Delete "$INSTDIR\icon.ico"
  Delete "$INSTDIR\HShare-source.zip"
  Delete "$INSTDIR\GPL-3.0.txt"
  Delete "$INSTDIR\HuaweiShare-NOTICE.txt"
  Delete "$INSTDIR\README.md"
  Delete "$SMPROGRAMS\${APP_NAME}.lnk"
  DeleteRegKey HKCU "${UNINSTALL_KEY}"
  Delete "$INSTDIR\Uninstall.exe"
  RMDir "$INSTDIR"
SectionEnd
