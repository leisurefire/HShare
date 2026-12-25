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
VIAddVersionKey /LANG=1033 "ProductName" "HShare"
VIAddVersionKey /LANG=1033 "FileDescription" "HShare Setup"
VIAddVersionKey /LANG=1033 "FileVersion" "${VERSION}"
VIAddVersionKey /LANG=1033 "LegalCopyright" "HShare contributors"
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
!insertmacro MUI_LANGUAGE "English"
!insertmacro MUI_LANGUAGE "SimpChinese"

LangString LockedFile ${LANG_ENGLISH} "Close HShare from the system tray and check file permissions. Cannot update or remove $1."
LangString LockedFile ${LANG_SIMPCHINESE} "无法更新或移除 $1。请从托盘退出 HShare 并检查文件权限后重试。"
LangString UpgradeFolder ${LANG_ENGLISH} "Upgrades use the existing folder $0. To change it, uninstall HShare in Windows Settings first."
LangString UpgradeFolder ${LANG_SIMPCHINESE} "升级将使用现有安装目录：$0。若要更换位置，请先从 Windows 设置卸载旧版，再运行安装程序。"
LangString EmptyFolder ${LANG_ENGLISH} "Choose a new or empty folder to avoid overwriting files."
LangString EmptyFolder ${LANG_SIMPCHINESE} "请选择一个新目录或空目录，避免覆盖已有文件。"
LangString WrongFolder ${LANG_ENGLISH} "This folder does not match the registered installation folder."
LangString WrongFolder ${LANG_SIMPCHINESE} "当前目录与已登记的安装目录不符。"

!macro DisplayLanguage
  System::Call 'kernel32::GetUserDefaultUILanguage() i .r0'
  IntOp $0 $0 & 0x3ff
  StrCpy $LANGUAGE ${LANG_ENGLISH}
  ${If} $0 == 4
    StrCpy $LANGUAGE ${LANG_SIMPCHINESE}
  ${EndIf}
!macroend

Function .onInit
  !insertmacro DisplayLanguage
FunctionEnd

Function un.onInit
  !insertmacro DisplayLanguage
FunctionEnd

!macro RequireWritableFile FILE
  ${If} ${FileExists} "$INSTDIR\${FILE}"
    System::Call 'kernel32::CreateFileW(w "$INSTDIR\${FILE}", i 0x40000000, i 7, p 0, i 3, i 0x00200000, p 0) p .r0'
    ${If} $0 == -1
      StrCpy $1 "${FILE}"
      MessageBox MB_ICONSTOP "$(LockedFile)" /SD IDOK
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
      MessageBox MB_ICONSTOP "$(UpgradeFolder)" /SD IDOK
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
      MessageBox MB_ICONSTOP "$(EmptyFolder)" /SD IDOK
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
  ; Older installers did not record hashes. Preserve their two helpers on
  ; upgrade without loading them or removing any unrelated files.
  ReadRegStr $0 HKCU "${UNINSTALL_KEY}" "DisplayVersion"
  StrCpy $0 $0 4
  ${If} $0 == "0.1."
    !insertmacro RequireWritableFile "honshare-winrt.exe"
    !insertmacro RequireWritableFile "hshare_lan.dll"
    ${If} ${FileExists} "$INSTDIR\honshare-winrt.exe"
    ${AndIfNot} ${FileExists} "$INSTDIR\honshare-winrt.exe.previous"
      Rename "$INSTDIR\honshare-winrt.exe" "$INSTDIR\honshare-winrt.exe.previous"
    ${EndIf}
    ${If} ${FileExists} "$INSTDIR\hshare_lan.dll"
    ${AndIfNot} ${FileExists} "$INSTDIR\hshare_lan.dll.previous"
      Rename "$INSTDIR\hshare_lan.dll" "$INSTDIR\hshare_lan.dll.previous"
    ${EndIf}
  ${EndIf}
  SetOutPath "$INSTDIR"
  File "${PAYLOAD}\HShare.exe"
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
    MessageBox MB_ICONSTOP "$(WrongFolder)" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
  !insertmacro RequireWritableFile "HShare.exe"
  Delete "$INSTDIR\HShare.exe"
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
