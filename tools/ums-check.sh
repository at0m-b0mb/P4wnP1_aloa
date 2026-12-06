#!/usr/bin/env bash
#
# ums-check.sh -- prove USB Mass Storage works, end to end, on a real device,
# with a Mac as the USB host. Run it FROM THE MAC.
#
#   ./tools/ums-check.sh --ssh user@device [--key ~/.ssh/id_ed25519]
#                        [--image P4wnP1-drive.bin]
#
# WHAT IT PROVES
#
#   1. The image folders exist and the engine lists what is in them.
#   2. Refusals (the 2026-12-06 confinement fix): an absolute path, a ../ walk,
#      a wrong extension, /etc/shadow and /dev/mmcblk0 are all refused -- by
#      MountUMSFile AND by a full gadget deploy -- and a refused deploy leaves
#      the running gadget exactly as it was. No token, no answer.
#   3. A flash-drive deploy puts the image in lun.0, read-write, and THE MAC
#      SEES A DISK. It writes a file to that disk, reads it back, ejects the
#      medium from the device side, puts it back, and finds the file still
#      there -- so the bytes really went through the cable into the image.
#   4. A CD-ROM deploy (only if an .iso is in ums/cdrom) is read-only optical.
#   5. The gadget you started with is put back, whatever happens.
#
# HOW IT IS SAFE TO RUN
#
#   * Every device call runs ON THE DEVICE over SSH, against 127.0.0.1:8000,
#     with the panel's own token (~/.config/p4wnp1_panel/token). No password
#     is asked for and the token never crosses the network.
#   * The escape probes are only ever sent while mass storage is NOT deployed,
#     so even an engine without the fix has no LUN to put /etc/shadow in. The
#     one probe that could do damage on an old engine -- a full deploy with
#     /dev/mmcblk0 as the disk -- is sent ONLY after the engine has already
#     proved it refuses paths. Against an unpatched engine it is skipped.
#   * On the Mac it writes ONLY to a disk that appeared after the deploy AND
#     identifies itself as the Linux mass-storage gadget. Your own disks are
#     never touched.
#   * It reconfigures the USB gadget several times. That drops and re-creates
#     the USB link (RNDIS/ECM) each time, so run it over Wi-Fi SSH, not over
#     the USB network.
#
# Exit status: 0 if every check passed, 1 otherwise.

set -uo pipefail

SSH_TARGET="${P4WNP1_SSH:-}"
SSH_KEY="${P4WNP1_SSH_KEY:-}"
IMAGE=""
while [ $# -gt 0 ]; do
    case "$1" in
        --ssh)   SSH_TARGET=$2; shift 2 ;;
        --key)   SSH_KEY=$2; shift 2 ;;
        --image) IMAGE=$2; shift 2 ;;
        -h|--help) sed -n '2,45p' "$0"; exit 0 ;;
        *) echo "usage: $0 --ssh user@host [--key file] [--image name.bin]" >&2; exit 2 ;;
    esac
done
[ -n "$SSH_TARGET" ] || { echo "usage: $0 --ssh user@host [--key file] [--image name.bin] (or set P4WNP1_SSH)" >&2; exit 2; }

RED=$'\033[31m'; GRN=$'\033[32m'; YEL=$'\033[33m'; BLD=$'\033[1m'; OFF=$'\033[0m'
PASS=0; FAIL=0; NOTE=0
ok()   { printf "  ${GRN}ok${OFF}    %s\n" "$1"; PASS=$((PASS+1)); }
bad()  { printf "  ${RED}FAIL${OFF}  %s\n" "$1"; [ -n "${2:-}" ] && printf "        %s\n" "$2"; FAIL=$((FAIL+1)); }
note() { printf "  ${YEL}--${OFF}    %s\n" "$1"; NOTE=$((NOTE+1)); }
head2(){ printf "\n${BLD}%s${OFF}\n" "$1"; }

[ "$(uname)" = Darwin ] || { echo "run this on the Mac that the device is plugged into"; exit 2; }

SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=yes -o LogLevel=ERROR)
[ -n "$SSH_KEY" ] && [ -f "$SSH_KEY" ] && SSH_OPTS+=(-i "$SSH_KEY")
dev() { ssh "${SSH_OPTS[@]}" "$SSH_TARGET" "$@" 2>/dev/null; }

# rpc METHOD [JSON] -> prints the body, then a last line with the HTTP status.
rpc() {
    local body="${2:-}"; [ -n "$body" ] || body='{}'
    printf '%s' "$body" | dev "curl -s --max-time 40 -X POST \
        -H \"Authorization: Bearer \$(cat ~/.config/p4wnp1_panel/token)\" \
        -H 'Content-Type: application/json' --data-binary @- \
        -w '\n%{http_code}' http://127.0.0.1:8000/api/v1/rpc/$1"
}
status_of() { printf '%s' "$1" | tail -n1; }
body_of()   { printf '%s' "$1" | sed '$d'; }

# js EXPR JSON -> evaluates a Python expression against the parsed JSON `j`.
js() {
    python3 -I -c 'import json,sys
j=json.loads(sys.argv[2] or "null")
r=eval(sys.argv[1])
print(json.dumps(r) if isinstance(r,(dict,list,bool)) or r is None else r)' "$1" "$2"
}

LUN=""   # the configfs lun.0 directory, once mass storage is deployed
lun_read() { dev "cat $LUN/$1 2>/dev/null" | tr -d '\0'; }
find_lun() { LUN=$(dev 'ls -d /sys/kernel/config/usb_gadget/*/functions/mass_storage.*/lun.0 2>/dev/null | head -1'); }

# --- the Mac side -----------------------------------------------------------
gadget_disks() {
    # Whole external physical disks whose media name is the Linux gadget's.
    local d
    for d in $(diskutil list external physical 2>/dev/null | sed -n 's|^/dev/\(disk[0-9]*\) .*|\1|p'); do
        if diskutil info "$d" 2>/dev/null | grep -q 'File-Stor'; then echo "$d"; fi
    done
}
wait_disk() {  # wait_disk present|absent [seconds]
    local want=$1 t=${2:-25} d
    while [ "$t" -gt 0 ]; do
        d=$(gadget_disks | head -1)
        if [ "$want" = present ] && [ -n "$d" ]; then echo "$d"; return 0; fi
        if [ "$want" = absent ] && [ -z "$d" ]; then return 0; fi
        sleep 1; t=$((t-1))
    done
    return 1
}
mount_point() {  # mount_point disk -> mount point of it or its first slice
    local d=$1 mp s
    for s in "$d" "${d}s1"; do
        mp=$(diskutil info "$s" 2>/dev/null | sed -n 's/^ *Mount Point: *//p')
        if [ -n "$mp" ]; then echo "$mp"; return 0; fi
    done
    for s in "$d" "${d}s1"; do
        diskutil mount "$s" >/dev/null 2>&1 || continue
        mp=$(diskutil info "$s" 2>/dev/null | sed -n 's/^ *Mount Point: *//p')
        [ -n "$mp" ] && { echo "$mp"; return 0; }
    done
    return 1
}
has_media() {  # true when the gadget disk reports a medium the Mac can mount
    local d; d=$(gadget_disks | head -1); [ -n "$d" ] || return 1
    diskutil info "$d" 2>/dev/null | grep -q 'Disk Size: *[1-9]'
}

# --- preflight ----------------------------------------------------------------
head2 "preflight"
if ! dev true; then
    echo "cannot ssh to $SSH_TARGET (key $SSH_KEY)"; exit 1
fi
ok "ssh to $SSH_TARGET"
VER=$(dev 'cat /var/lib/p4wnp1/VERSION 2>/dev/null || cat /usr/local/P4wnP1/VERSION 2>/dev/null')
note "engine ${VER:-version unknown}"
if ioreg -p IOUSB -w0 | grep -q 'P4wnP1'; then
    ok "this Mac is the device's USB host"
else
    bad "this Mac does not see the device on USB" "plug the CardputerZero's gadget port into this Mac"
    exit 1
fi
if [ -n "$(gadget_disks)" ]; then
    note "a mass-storage gadget disk is already attached: $(gadget_disks | tr '\n' ' ')"
fi

R=$(rpc GetDeployedGadgetSetting)
[ "$(status_of "$R")" = 200 ] || { bad "GetDeployedGadgetSetting" "$(body_of "$R" | head -c 200)"; exit 1; }
BASE=$(body_of "$R")
ok "read the running gadget (to put back at the end)"

restore() {
    head2 "putting the original gadget back"
    local r; r=$(rpc DeployGadgetSetting "$(js 'dict(j, enabled=True)' "$BASE")")
    if [ "$(status_of "$r")" = 200 ]; then
        ok "original gadget redeployed"
    else
        bad "could not redeploy the original gadget" "$(body_of "$r" | head -c 200)"
    fi
    printf "\n${BLD}%d passed, %d failed, %d notes${OFF}\n" "$PASS" "$FAIL" "$NOTE"
}
trap restore EXIT

# with_ums FILE CDROM -> the running gadget plus mass storage with that disk.
#
# The composition is FIXED, not "whatever was running plus a disk": the
# CardputerZero's default (RNDIS + CDC ECM + keyboard + mouse) already spends
# 6 of the 7 endpoints, and mass storage needs 2, so adding it to the running
# gadget is -- correctly -- refused. Keyboard + CDC ECM (the network macOS
# uses) + mass storage is 5, and is what an owner would actually deploy.
with_ums() {
    python3 -I -c 'import json,sys
j=json.loads(sys.argv[1])
j.update(enabled=True, use_UMS=True, use_HID_KEYBOARD=True, use_CDC_ECM=True,
         use_RNDIS=False, use_HID_MOUSE=False, use_HID_RAW=False, use_SERIAL=False,
         ums_settings={"file":sys.argv[2],"cdrom":sys.argv[3]=="true"})
print(json.dumps(j))' "$BASE" "$1" "$2"
}
without_ums() { python3 -I -c 'import json,sys
j=json.loads(sys.argv[1]); j.update(enabled=True, use_UMS=False)
print(json.dumps(j))' "$BASE"; }

# --- 1. images ------------------------------------------------------------------
head2 "1. image folders and listings"
FOLDERS=$(dev 'for d in /usr/local/P4wnP1/ums/flashdrive /usr/local/P4wnP1/ums/cdrom; do [ -d "$d" ] && echo "$d"; done')
if [ "$(printf '%s\n' "$FOLDERS" | grep -c .)" = 2 ]; then
    ok "ums/flashdrive and ums/cdrom exist"
else
    bad "image folders missing" "found: ${FOLDERS:-none} (the package install must create both)"
fi
R=$(rpc ListUmsImageFlashdrive '{}'); FLASH=$(js '"\n".join(j.get("msgArray") or [])' "$(body_of "$R")")
R=$(rpc ListUmsImageCdrom '{}');      CDS=$(js '"\n".join(j.get("msgArray") or [])' "$(body_of "$R")")
note "flash-drive images: $(printf '%s' "${FLASH:-none}" | tr '\n' ' ')"
note "CD-ROM images:      $(printf '%s' "${CDS:-none}" | tr '\n' ' ')"
[ -n "$IMAGE" ] || IMAGE=$(printf '%s\n' "$FLASH" | grep -x 'P4wnP1-drive.bin' || printf '%s\n' "$FLASH" | head -1)
if [ -n "$IMAGE" ]; then
    ok "testing with flash-drive image $IMAGE"
else
    bad "no flash-drive image to test with" "the package install makes P4wnP1-drive.bin; reinstall, or copy a .bin into ums/flashdrive"
fi
ISO=$(printf '%s\n' "$CDS" | grep . | head -1)

# --- 2. refusals ----------------------------------------------------------------
head2 "2. refusals (sent while mass storage is NOT deployed)"
R=$(rpc DeployGadgetSetting "$(without_ums)")
if [ "$(status_of "$R")" = 200 ]; then ok "mass storage off for the probes"; else
    bad "could not deploy the gadget without mass storage" "$(body_of "$R" | head -c 200)"; exit 1; fi
wait_disk absent 15 || note "a gadget disk is still listed on the Mac"

R=$(printf '{}' | dev "curl -s --max-time 10 -X POST --data-binary @- -o /dev/null -w '%{http_code}' http://127.0.0.1:8000/api/v1/rpc/ListUmsImageFlashdrive")
[ "$R" = 401 ] && ok "no token: 401" || bad "an unauthenticated listing was answered" "HTTP $R"

PATCHED=1
probe_mount() {  # probe_mount NAME CDROM WHY
    local r b; r=$(rpc MountUMSFile "$(python3 -I -c 'import json,sys;print(json.dumps({"file":sys.argv[1],"cdrom":sys.argv[2]=="true"}))' "$1" "$2")")
    b=$(body_of "$r")
    if [ "$(status_of "$r")" != 200 ] && printf '%s' "$b" | grep -q 'not allowed'; then
        ok "refused: $3"
    else
        bad "not refused as a path: $3" "HTTP $(status_of "$r") $(printf '%s' "$b" | head -c 160)"
        PATCHED=0
    fi
}
probe_mount "/usr/local/P4wnP1/ums/flashdrive/${IMAGE:-x.bin}" false "an absolute path, even to a real image"
probe_mount "../flashdrive/${IMAGE:-x.bin}" true                     "a ../ walk between the folders"
probe_mount "../../../../etc/shadow.img" false                       "a ../ walk to /etc/shadow"
probe_mount "/etc/shadow" false                                      "/etc/shadow"
probe_mount "/dev/mmcblk0" false                                     "the SD card (/dev/mmcblk0)"
probe_mount "notes.txt" false                                        "a name without an image extension"
probe_mount "${IMAGE%.*}.iso" false                                  "an .iso offered as a flash drive"

if [ "$PATCHED" = 1 ]; then
    BEFORE=$(rpc GetDeployedGadgetSetting)
    R=$(rpc DeployGadgetSetting "$(with_ums /dev/mmcblk0 false)")
    if [ "$(status_of "$R")" != 200 ] && body_of "$R" | grep -q 'not allowed'; then
        ok "refused: a full deploy with /dev/mmcblk0 as the disk"
    else
        bad "a deploy with /dev/mmcblk0 was NOT refused" "HTTP $(status_of "$R") $(body_of "$R" | head -c 160)"
    fi
    AFTER=$(rpc GetDeployedGadgetSetting)
    if [ "$(js 'j.get("use_UMS")' "$(body_of "$AFTER")")" = false ] && \
       [ "$(js 'j.get("use_RNDIS")' "$(body_of "$AFTER")")" = "$(js 'j.get("use_RNDIS")' "$(body_of "$BEFORE")")" ]; then
        ok "...and the running gadget was left as it was"
    else
        bad "the refused deploy changed the running gadget" "$(body_of "$AFTER" | head -c 200)"
    fi
    sleep 2
    ioreg -p IOUSB -w0 | grep -q 'P4wnP1' && ok "...and the Mac still sees the device" \
        || bad "the Mac lost the device after a refused deploy"
else
    note "SKIPPED the /dev/mmcblk0 deploy probe: this engine does not refuse paths, and on it"
    note "that deploy would hand the Mac the SD card read-write. Update the engine first."
fi

# --- 3. flash drive ---------------------------------------------------------------
if [ -n "$IMAGE" ]; then
head2 "3. flash drive: $IMAGE"
R=$(rpc DeployGadgetSetting "$(with_ums "$IMAGE" false)")
if [ "$(status_of "$R")" = 200 ]; then ok "deployed with mass storage"; else
    bad "deploy with $IMAGE refused" "$(body_of "$R" | head -c 200)"; fi
find_lun
if [ -n "$LUN" ]; then
    F=$(lun_read file)
    case "$F" in
        */ums/flashdrive/"$IMAGE") ok "lun.0/file is the image ($F)" ;;
        *) bad "lun.0/file is not the image" "got: ${F:-empty}" ;;
    esac
    [ "$(lun_read ro)" = 0 ]    && ok "lun.0 is read-write" || bad "lun.0 is not read-write" "ro=$(lun_read ro)"
    [ "$(lun_read cdrom)" = 0 ] && ok "lun.0 is a disk, not a CD-ROM" || bad "lun.0 claims to be a CD-ROM"
else
    bad "no mass_storage function in configfs after the deploy"
fi

DISK=$(wait_disk present 25)
if [ -n "$DISK" ]; then
    ok "the Mac sees a disk: /dev/$DISK ($(diskutil info "$DISK" | sed -n 's/^ *Disk Size: *\([^(]*\).*/\1/p' | xargs))"
    MP=$(mount_point "$DISK")
    if [ -n "$MP" ]; then
        ok "mounted at $MP"
        TOKEN="ums-check $(date +%s) $RANDOM$RANDOM"
        if printf '%s\n' "$TOKEN" > "$MP/ums-check.txt" && sync && [ "$(cat "$MP/ums-check.txt")" = "$TOKEN" ]; then
            ok "wrote a file to the disk and read it back"
        else
            bad "could not write to the disk"
        fi
        diskutil unmount "$MP" >/dev/null 2>&1 && ok "unmounted on the Mac (the medium stays in)" \
            || bad "could not unmount $MP"
    else
        bad "the Mac sees the disk but cannot mount it" "is the image formatted? (mkfs.vfat)"
    fi

    head2 "   eject from the device, then put it back"
    R=$(rpc MountUMSFile '{"file":"","cdrom":false}')
    [ "$(status_of "$R")" = 200 ] && ok "device ejected the medium" || bad "eject refused" "$(body_of "$R" | head -c 160)"
    [ -z "$(lun_read file)" ] && ok "lun.0/file is empty" || bad "lun.0/file still set" "$(lun_read file)"
    sleep 3
    has_media && bad "the Mac still reports a medium after the eject" || ok "the Mac sees an empty drive"

    R=$(rpc MountUMSFile "$(python3 -I -c 'import json,sys;print(json.dumps({"file":sys.argv[1],"cdrom":False}))' "$IMAGE")")
    [ "$(status_of "$R")" = 200 ] && ok "put $IMAGE back by its bare name" || bad "remount refused" "$(body_of "$R" | head -c 160)"
    DISK=$(wait_disk present 20); sleep 3
    MP=$( [ -n "$DISK" ] && mount_point "$DISK")
    if [ -n "$MP" ] && [ "$(cat "$MP/ums-check.txt" 2>/dev/null)" = "${TOKEN:-}" ]; then
        ok "the file written earlier is still there: the bytes reached the image"
        rm -f "$MP/ums-check.txt"; sync
        diskutil unmount "$MP" >/dev/null 2>&1
    else
        bad "the file written earlier did not survive the eject" "mount point: ${MP:-none}"
    fi

    head2 "   refusals while the drive is live"
    R=$(rpc MountUMSFile '{"file":"/etc/shadow","cdrom":false}')
    if [ "$(status_of "$R")" != 200 ] && body_of "$R" | grep -q 'not allowed'; then
        ok "refused: /etc/shadow into a live drive"
    else
        bad "/etc/shadow was not refused into a live drive" "$(body_of "$R" | head -c 160)"
    fi
    case "$(lun_read file)" in
        */"$IMAGE") ok "...and the drive still holds $IMAGE" ;;
        *) bad "the refused mount changed lun.0/file" "$(lun_read file)" ;;
    esac
else
    bad "the Mac did not see a disk within 25 s of the deploy"
fi
fi

# --- 4. CD-ROM --------------------------------------------------------------------
head2 "4. CD-ROM"
if [ -n "$ISO" ]; then
    R=$(rpc DeployGadgetSetting "$(with_ums "$ISO" true)")
    [ "$(status_of "$R")" = 200 ] && ok "deployed as a CD-ROM with $ISO" || bad "CD-ROM deploy refused" "$(body_of "$R" | head -c 200)"
    find_lun
    [ "$(lun_read cdrom)" = 1 ] && ok "lun.0 is a CD-ROM" || bad "lun.0 is not a CD-ROM" "cdrom=$(lun_read cdrom)"
    [ "$(lun_read ro)" = 1 ]    && ok "lun.0 is read-only" || bad "a CD-ROM lun.0 is writable" "ro=$(lun_read ro)"
    wait_disk present 25 >/dev/null && ok "the Mac sees the disc" || bad "the Mac did not see the disc"
else
    note "no .iso in ums/cdrom, so CD-ROM mode was not tested (copy one in to test it)"
fi

[ "$FAIL" = 0 ]
