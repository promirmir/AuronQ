package main

import (
 "fmt"
 "os"
 "path/filepath"
 "regexp"
)

const testNetwork = "{\n  \"name\": \"AuronQ Mainnet\",\n  \"protocol_version\": 1,\n  \"network_byte\": 81,\n  \"founder_address\": \"aurq1keaacmqgcvostprfhfejx55noyd746frjzv3qusb62lmutxurypahx7yiqq3mbg2lq\",\n  \"genesis\": {\n    \"header\": {\n      \"version\": 2,\n      \"pow_algo\": 1,\n      \"height\": 0,\n      \"prev_hash\": \"00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000\",\n      \"merkle_root\": \"4ec627ff8d4b6ec5957fd476d60d0b5cbc533476206983bdda1dcea08554198e84a987036fd223aca6b330a926fcba54365e98008a154061f35b46f49bff60be\",\n      \"timestamp\": 1790951480,\n      \"target\": \"003fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff\",\n      \"nonce\": 169\n    },\n    \"transactions\": [\n      {\n        \"version\": 1,\n        \"coinbase\": true,\n        \"outputs\": [\n          {\n            \"value\": 21000000000000,\n            \"scheme\": 1,\n            \"key_hash\": \"3206155d29be2539489bf7ad7607fe78b14e6bb85241f696ca4ef48e1e03dff8\"\n          }\n        ],\n        \"lock_height\": 0\n      }\n    ]\n  },\n  \"seed_peers\": [\n    \"http://149.202.91.156:18444\",\n    \"http://15.235.225.214:18444\",\n    \"http://164.132.169.5:18444\",\n    \"http://51.222.240.201:18444\",\n    \"http://13.140.74.146:18444\",\n    \"http://146.59.217.34:18444\",\n    \"http://194.110.207.11:18444\",\n    \"http://47.165.130.205:18444\"\n  ],\n  \"coinbase_maturity\": 100,\n  \"bootstrap_manifests\": [\n    \"https://raw.githubusercontent.com/promirmir/AuronQ/main/bootstrap.json\",\n    \"https://raw.githubusercontent.com/promirmir/AuronQ/automation/peer-registry/bootstrap.json\"\n  ],\n  \"dns_seeds\": []\n}\n"
const testBootstrap = "{\n  \"network_id\": \"44e62c2ace002a6660c14e252173c1aa303529c68e40c998e92da2b453f44f30b1e58c94d533587e2186004593fb856c433fcdb5418ed430ec8617e29529365c\",\n  \"peers\": [\n    \"http://45.88.201.77:18444\",\n    \"http://54.38.81.30:18444\",\n    \"http://149.202.91.156:18444\",\n    \"http://15.235.225.214:18444\",\n    \"http://164.132.169.5:18444\",\n    \"http://51.222.240.201:18444\",\n    \"http://206.174.119.170:18444\",\n    \"http://13.140.74.146:18444\",\n    \"http://146.59.217.34:18444\",\n    \"http://194.110.207.11:18444\",\n    \"http://47.165.130.205:18444\"\n  ],\n  \"expires_at\": 0\n}\n"

// Stage only canonical public block files. Never read a wallet, peer store,
// snapshot or pending transaction. Publish a complete copy by directory rename.
func stageBlocks(src, dest string, progress func(string,int,int)) error {
 if _,err:=os.Lstat(dest); err==nil { return nil } else if !os.IsNotExist(err){return err}
 progress("scan",0,0)
 fi,err:=os.Lstat(src)
 if os.IsNotExist(err){return nil}
 if err!=nil{return err}
 if !fi.IsDir() || fi.Mode()&os.ModeSymlink!=0{return fmt.Errorf("invalid blocks directory")}
 files,err:=os.ReadDir(src)
 if err!=nil{return err}
 names:=[]string{}
 valid:=regexp.MustCompile("^[0-9]{12}[.]json$")
 for _,f:=range files {
  if !valid.MatchString(f.Name()){continue}
  if !f.Type().IsRegular()||f.Name()!=fmt.Sprintf("%012d.json",len(names)){return fmt.Errorf("nieciągła lub nieprawidłowa kopia bloków: %s",f.Name())}
  names=append(names,f.Name())
 }
 if len(names)==0{return nil}
 stage,err:=os.MkdirTemp(filepath.Dir(dest),".block-copy-")
 if err!=nil{return err}
 defer os.RemoveAll(stage)
 progress("copy",0,len(names))
 for i,name:=range names {
  data,err:=os.ReadFile(filepath.Join(src,name))
  if err!=nil{return err}
  if err=os.WriteFile(filepath.Join(stage,name),data,0600);err!=nil{return err}
  progress("copy",i+1,len(names))
 }
 return os.Rename(stage,dest)
}
