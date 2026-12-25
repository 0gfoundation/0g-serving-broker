// SPDX-License-Identifier: MIT
pragma solidity 0.8.30;

import {TeeTLSVendorRegistry as Registry} from "../src/TeeTLSVendorRegistry.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";

interface VmTest {
    function toString(uint256 value) external pure returns (string memory);
    function expectRevert(bytes4 selector) external;
    function prank(address sender) external;
}

contract RegistryTest {
    VmTest private constant vm = VmTest(address(uint160(uint256(keccak256("hevm cheat code")))));
    Registry private r;
    address private constant guardian = address(2);
    address private constant other = address(3);
    string private constant a = "https://a.example/v1";
    string private constant b = "https://b.example/v2";

    function setUp() public {
        r = deploy(address(this), guardian);
    }

    function deploy(address pub, address guard) public returns (Registry) {
        return Registry(
            address(
                new TransparentUpgradeableProxy(
                    address(new Registry()), address(4), abi.encodeCall(Registry.initialize, (pub, guard))
                )
            )
        );
    }

    function testListAndExactScope() public {
        require(!r.isAllowed("one", a) && r.getAllVendors().length == 0);
        r.addVendor("one", a);
        r.addVendor("one", b);
        r.addVendor("two", b);
        require(!r.isAllowed("two", a) && !r.isAllowed("one", "https://a.example/v2"));
        vm.prank(guardian);
        r.disableVendor("one", b);
        Registry.Vendor[] memory all = r.getAllVendors();
        require(all.length == 3 && !all[1].enabled && r.getEnabledVendors().length == 2);
        require(r.vendorId(all[1].identity, all[1].origin) == keccak256(abi.encode("one", b)));
        bytes32[] memory ids = new bytes32[](4);
        ids[0] = r.vendorId("one", a);
        ids[1] = r.vendorId("one", b);
        ids[2] = r.vendorId("two", b);
        bool[] memory ok = r.isAllowedBatch(ids);
        require(ok.length == 4 && ok[0] && !ok[1] && ok[2] && !ok[3]);
        r.enableVendor("one", b);
        require(r.getEnabledVendors().length == 3 && r.isAllowed("one", b));
    }

    function testIdentityLengthMatchesRouter() public {
        string memory name = "01234567890123456789012345678901234567890123456789";
        r.addVendor(name, a);
        require(r.isAllowed(name, a));
        vm.expectRevert(Registry.InvalidVendor.selector);
        r.addVendor(string.concat(name, "x"), a);
    }

    function testInvalidRegistration() public {
        vm.expectRevert(Registry.InvalidAddress.selector);
        this.deploy(address(0), guardian);
        vm.expectRevert(Registry.InvalidAddress.selector);
        this.deploy(other, address(0));
        vm.expectRevert(Registry.InvalidVendor.selector);
        r.addVendor("bad--name", a);
        string[7] memory invalid = [
            "http://host",
            "https://",
            "https://host/",
            "https://host?k",
            "https://*.host",
            "https://x@host",
            "https://host#"
        ];
        for (uint256 i; i < invalid.length; ++i) {
            vm.expectRevert(Registry.InvalidVendor.selector);
            r.addVendor("one", invalid[i]);
        }
        vm.expectRevert(Registry.UnknownVendor.selector);
        r.enableVendor("one", a);
        r.addVendor("one", a);
        vm.expectRevert(Registry.AlreadyExists.selector);
        r.addVendor("one", a);
        vm.expectRevert(Registry.Unchanged.selector);
        r.enableVendor("one", a);
        r.disableVendor("one", a);
        vm.expectRevert(Registry.AlreadyExists.selector);
        r.addVendor("one", a);
    }

    function denied(address caller) private {
        vm.expectRevert(Registry.Unauthorized.selector);
        vm.prank(caller);
    }

    function testRoles() public {
        denied(guardian);
        r.addVendor("one", a);
        r.addVendor("one", a);
        denied(other);
        r.disableVendor("one", a);
        r.disableVendor("one", a);
        denied(guardian);
        r.enableVendor("one", a);
        denied(guardian);
        r.proposePublisher(guardian);
        denied(guardian);
        r.proposeGuardian(other);
        r.proposeGuardian(other);
        denied(guardian);
        r.acceptGuardian();
        vm.prank(other);
        r.acceptGuardian();
        require(r.guardian() == other && r.pendingGuardian() == address(0));
        r.enableVendor("one", a);
        denied(guardian);
        r.disableVendor("one", a);
        vm.prank(other);
        r.disableVendor("one", a);
        r.proposePublisher(other);
        r.proposePublisher(address(0));
        denied(other);
        r.acceptPublisher();
        r.proposePublisher(other);
        vm.prank(other);
        r.acceptPublisher();
        require(r.publisher() == other && r.pendingPublisher() == address(0));
        denied(address(this));
        r.enableVendor("one", a);
    }

    function testFuzzOriginIsolation(uint64 suffix) public {
        string memory origin = string.concat("https://a.example/region/", vm.toString(suffix));
        r.addVendor("one", origin);
        require(r.isAllowed("one", origin) && !r.isAllowed("two", origin) && !r.isAllowed("one", a));
    }
}
