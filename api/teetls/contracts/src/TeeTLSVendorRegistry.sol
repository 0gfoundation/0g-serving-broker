// SPDX-License-Identifier: MIT
pragma solidity 0.8.30;

import {Initializable} from "@openzeppelin/contracts/proxy/utils/Initializable.sol";

/// @notice Public HTTPS origins approved for TeeTLS. Never put credentials in an origin.
contract TeeTLSVendorRegistry is Initializable {
    struct Vendor {
        string identity;
        string origin;
        bool enabled;
    }

    // Proxy storage: append fields only. Never reorder or extend the Vendor array element.
    address public publisher;
    address public guardian;
    address public pendingPublisher;
    address public pendingGuardian;

    Vendor[] private vendors;
    mapping(bytes32 => uint256) private indexPlusOne;

    error Unauthorized();
    error InvalidAddress();
    error InvalidVendor();
    error UnknownVendor();
    error AlreadyExists();
    error Unchanged();

    event VendorAdded(bytes32 indexed id, string identity, string origin);
    event VendorStatus(bytes32 indexed id, bool enabled);
    event RoleProposed(bool indexed isPublisher, address indexed nominee);
    event RoleChanged(bool indexed isPublisher, address indexed holder);

    /// @custom:oz-upgrades-unsafe-allow constructor
    constructor() {
        _disableInitializers();
    }

    function initialize(address publisher_, address guardian_) external initializer {
        if (publisher_ == address(0) || guardian_ == address(0)) revert InvalidAddress();
        publisher = publisher_;
        guardian = guardian_;
        emit RoleChanged(true, publisher_);
        emit RoleChanged(false, guardian_);
    }

    modifier onlyPublisher() {
        if (msg.sender != publisher) revert Unauthorized();
        _;
    }

    function proposePublisher(address nominee) external onlyPublisher {
        pendingPublisher = nominee; // Zero cancels a pending transfer.
        emit RoleProposed(true, nominee);
    }

    function acceptPublisher() external {
        if (msg.sender != pendingPublisher) revert Unauthorized();
        publisher = msg.sender;
        delete pendingPublisher;
        emit RoleChanged(true, msg.sender);
    }

    function proposeGuardian(address nominee) external onlyPublisher {
        pendingGuardian = nominee;
        emit RoleProposed(false, nominee);
    }

    function acceptGuardian() external {
        if (msg.sender != pendingGuardian) revert Unauthorized();
        guardian = msg.sender;
        delete pendingGuardian;
        emit RoleChanged(false, msg.sender);
    }

    function vendorId(string memory identity, string memory origin) public pure returns (bytes32) {
        return keccak256(abi.encode(identity, origin));
    }

    // Reject obvious input mistakes. Egress additionally validates the parsed URL
    // and matches the exact string, without prefix, wildcard or suffix matching.
    function _validate(bytes calldata name, bytes calldata url) private pure {
        if (
            name.length == 0 || name.length > 50 || url.length <= 8 || url.length > 512 || bytes8(url[:8]) != "https://"
                || url[8] == "/" || url[url.length - 1] == "/"
        ) revert InvalidVendor();
        for (uint256 i; i < name.length; ++i) {
            bytes1 c = name[i];
            if (
                (c < "a" || c > "z") && (c < "0" || c > "9")
                    && (c != "-" || i == 0 || i + 1 == name.length || name[i - 1] == "-")
            ) revert InvalidVendor();
        }
        for (uint256 i = 8; i < url.length; ++i) {
            bytes1 c = url[i];
            if (c <= 0x20 || c >= 0x7f || c == "?" || c == "#" || c == "@" || c == "%" || c == "*" || c == 0x5c) {
                revert InvalidVendor();
            }
        }
    }

    function addVendor(string calldata identity, string calldata origin) external onlyPublisher {
        _validate(bytes(identity), bytes(origin));
        bytes32 id = vendorId(identity, origin);
        if (indexPlusOne[id] != 0) revert AlreadyExists();
        vendors.push(Vendor(identity, origin, true));
        indexPlusOne[id] = vendors.length;
        emit VendorAdded(id, identity, origin);
        emit VendorStatus(id, true);
    }

    function enableVendor(string calldata identity, string calldata origin) external onlyPublisher {
        _set(vendorId(identity, origin), true);
    }

    function disableVendor(string calldata identity, string calldata origin) external {
        if (msg.sender != publisher && msg.sender != guardian) revert Unauthorized();
        _set(vendorId(identity, origin), false);
    }

    function _set(bytes32 id, bool enabled) private {
        uint256 i = indexPlusOne[id];
        if (i == 0) revert UnknownVendor();
        Vendor storage v = vendors[i - 1];
        if (v.enabled == enabled) revert Unchanged();
        v.enabled = enabled;
        emit VendorStatus(id, enabled);
    }

    function isAllowed(string calldata identity, string calldata origin) external view returns (bool) {
        return _allowed(vendorId(identity, origin));
    }

    function _allowed(bytes32 id) private view returns (bool) {
        uint256 i = indexPlusOne[id];
        return i != 0 && vendors[i - 1].enabled;
    }

    // One bounded read per Egress refresh, independent of historical vendor count.
    function isAllowedBatch(bytes32[] calldata ids) external view returns (bool[] memory result) {
        result = new bool[](ids.length);
        for (uint256 i; i < ids.length; ++i) {
            result[i] = _allowed(ids[i]);
        }
    }

    function getAllVendors() external view returns (Vendor[] memory) {
        return vendors;
    }

    function getEnabledVendors() external view returns (Vendor[] memory result) {
        uint256 n;
        for (uint256 i; i < vendors.length; ++i) {
            if (vendors[i].enabled) ++n;
        }
        result = new Vendor[](n);
        n = 0;
        for (uint256 i; i < vendors.length; ++i) {
            if (vendors[i].enabled) result[n++] = vendors[i];
        }
    }
}
